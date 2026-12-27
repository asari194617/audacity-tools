package measurements

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"time"

	"github.com/asari194617/audacity-tools/internal/diagnostic"
)

// CaptureRun holds the scoped ledger directories and serializes duplex writers
// through the entire capture sequence, including across CLI and MCP processes.
type CaptureRun struct {
	read, write *os.Root
	lock        *os.File
	points      map[string]Point
}

type CaptureSlot struct {
	TargetFrequencyHz float64
	measurementID     string
	attemptID         string
	requestDigest     string
}

func (ledger Ledger) OpenCaptureRun(ctx context.Context, directory string) (*CaptureRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	read, write, err := ledger.openForUpdate(directory)
	if err != nil {
		return nil, err
	}
	run := &CaptureRun{read: read, write: write}
	ready := false
	defer func() {
		if !ready {
			run.Close()
		}
	}()
	run.lock, err = lockCaptureDirectory(write)
	if err != nil {
		return nil, err
	}
	plan, err := loadPlan(read)
	if err != nil {
		return nil, err
	}
	run.points = make(map[string]Point, len(plan.Points))
	for _, point := range plan.Points {
		run.points[point.MeasurementID] = point
	}
	ready = true
	return run, nil
}

func (run *CaptureRun) Close() {
	if run.lock != nil {
		run.lock.Close()
	}
	run.read.Close()
	run.write.Close()
}

func (run *CaptureRun) Lookup(ctx context.Context, measurementID, attemptID string, request []byte) (CaptureSlot, Attempt, error) {
	if err := ctx.Err(); err != nil {
		return CaptureSlot{}, Attempt{}, err
	}
	if !validID(measurementID) || !validID(attemptID) {
		return CaptureSlot{}, Attempt{}, errors.New("measurement_id and attempt_id must contain 1 to 256 bytes without control characters or surrounding whitespace")
	}
	point, found := run.points[measurementID]
	if !found {
		return CaptureSlot{}, Attempt{}, errors.New("measurement_id is absent from the manifest")
	}
	slot := CaptureSlot{point.TargetFrequencyHz, measurementID, attemptID, digest(request)}
	name := attemptName(measurementID, attemptID)
	previous, err := replayAttempt(run.read, run.write, name, slot.requestDigest)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return slot, previous, err
}

// Save analyzes the staged WAV before publishing anything. The snapshot is
// durable before the attempt entry is linked. The attempt entry is the commit
// point, including when syncing the directory afterward reports an error.
func (run *CaptureRun) Save(ctx context.Context, slot CaptureSlot, capturedAt time.Time,
	build func(io.Writer) error, analyze func(io.ReadSeeker, int64) (*Analysis, error)) (Attempt, error) {
	tag := rand.Text()
	staged, wav := ".capture-"+tag, "wav-"+tag+".wav"
	file, err := run.write.OpenFile(staged, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Attempt{}, diagnostic.FileError("stage measurement WAV", err)
	}
	defer run.write.Remove(staged)
	defer file.Close()
	if err := build(file); err != nil {
		return Attempt{}, diagnostic.FileError("write measurement WAV", err)
	}
	info, err := file.Stat()
	if err != nil {
		return Attempt{}, diagnostic.FileError("inspect staged measurement WAV", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return Attempt{}, diagnostic.FileError("rewind staged measurement WAV", err)
	}
	analysis, err := analyze(file, info.Size())
	if err != nil {
		return Attempt{}, err
	}
	if err := validateAnalysis(analysis, ""); err != nil {
		return Attempt{}, err
	}
	attempt := Attempt{
		Capture:  Capture{MeasurementID: slot.measurementID, AttemptID: slot.attemptID, CapturedAt: capturedAt.UTC(), WAV: wav},
		Analysis: analysis,
	}
	data, err := encodeJSON(attemptRecord{RequestDigest: slot.requestDigest, Attempt: attempt}, maxEventBytes)
	if err != nil {
		return Attempt{}, err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return Attempt{}, diagnostic.FileError("sync measurement WAV", err)
	}
	if err := ctx.Err(); err != nil {
		return Attempt{}, err
	}
	if err := run.write.Link(staged, wav); err != nil {
		return Attempt{}, diagnostic.FileError("publish measurement WAV", err)
	}
	committed := false
	defer func() {
		if !committed {
			run.write.Remove(wav)
		}
	}()
	if err := syncDirectory(run.write); err != nil {
		return Attempt{}, err
	}
	committed, err = publishEntry(ctx, run.write, attemptName(slot.measurementID, slot.attemptID), data)
	if !committed {
		return Attempt{}, err
	}
	return attempt, err
}
