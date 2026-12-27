package recording

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/measurements"
	"github.com/asari194617/audacity-tools/internal/transport"
)

type preparedCapture struct {
	slot     measurements.CaptureSlot
	previous *DuplexStepResult
}

type storedDuplexCapture struct {
	Selection DuplexSelection  `json:"selection"`
	Step      DuplexStepResult `json:"step"`
}

func prepareDuplexCaptures(ctx context.Context, run *measurements.CaptureRun, request DuplexRequest) ([]preparedCapture, *DuplexSelection, error) {
	captures := make([]preparedCapture, len(request.Steps))
	seen := make(map[[2]string]bool, len(captures))
	var previousSelection *DuplexSelection
	for i, step := range request.Steps {
		if step.Output != "" {
			return nil, nil, errors.New("omit step output when ledger_directory is set; the ledger saves the response WAV")
		}
		key := [2]string{step.MeasurementID, step.AttemptID}
		if seen[key] {
			return nil, nil, errors.New("measurement_id and attempt_id pairs must be unique within a duplex request")
		}
		seen[key] = true
		// The step definition and requested routing determine attempt identity.
		// The step's position and the ledger's path can change on a retry.
		recipe, err := json.Marshal(struct {
			Version   int
			Selection DuplexSelection
			Step      DuplexStep
		}{1, request.selection(), step})
		if err != nil {
			return nil, nil, err
		}
		slot, previous, err := run.Lookup(ctx, step.MeasurementID, step.AttemptID, recipe)
		if err != nil {
			return nil, nil, fmt.Errorf("duplex step %d: %w", i, err)
		}
		captures[i].slot = slot
		if previous.AttemptID == "" {
			continue
		}
		stored, err := replayDuplexCapture(previous)
		if err != nil {
			return nil, nil, err
		}
		if previousSelection != nil && !previousSelection.matches(stored.Selection) {
			return nil, nil, errors.New("stored duplex attempts used different device settings; replay them in separate requests")
		}
		previousSelection = &stored.Selection
		captures[i].previous = &stored.Step
	}
	return captures, previousSelection, nil
}

func replayDuplexCapture(attempt measurements.Attempt) (storedDuplexCapture, error) {
	var stored storedDuplexCapture
	if attempt.Analysis == nil || attempt.WAV == "" {
		return stored, errors.New("stored attempt is missing its duplex verification or WAV")
	}
	data, err := json.Marshal(attempt.Analysis.Result)
	if err != nil {
		return stored, err
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return stored, err
	}
	if stored.Step.Verification == nil || stored.Step.Timing == nil {
		return stored, errors.New("stored attempt is missing its duplex capture result")
	}
	if stored.Selection.InputDeviceID == "" || stored.Selection.OutputDeviceID == "" ||
		stored.Selection.SampleRate <= 0 || len(stored.Selection.InputChannels) == 0 {
		return stored, errors.New("stored attempt is missing its resolved duplex devices")
	}
	stored.Step.MeasurementID, stored.Step.AttemptID = attempt.MeasurementID, attempt.AttemptID
	stored.Step.LedgerWAV, stored.Step.Published, stored.Step.Replayed = attempt.WAV, true, true
	return stored, nil
}

func storeDuplexCapture(ctx context.Context, run *measurements.CaptureRun, slot measurements.CaptureSlot,
	selection DuplexSelection, step *DuplexStepResult, capturedAt time.Time, pcm []byte) error {
	attempt, err := run.Save(ctx, slot, capturedAt, func(file io.Writer) error {
		return audio.WriteRecordingWAV(ctx, file, selection.SampleRate, len(selection.InputChannels), pcm)
	}, func(file io.ReadSeeker, size int64) (*measurements.Analysis, error) {
		metrics, err := audio.VerifyCapturedWAV(ctx, file, size, slot.TargetFrequencyHz)
		if err != nil {
			return nil, err
		}
		verified, err := verifyCaptureFrames(*step, metrics)
		if err != nil {
			return nil, err
		}
		step.Verification = &verified
		saved := *step
		saved.Outcome, saved.Published = jobs.NewOutcome(nil), true
		analysis := &measurements.Analysis{
			Status: "passed",
			Result: map[string]any{"selection": selection, "step": saved},
		}
		if verified.ClippedSamples > 0 {
			analysis.Status = "flagged"
			analysis.Reasons = []string{"clipping"}
		}
		return analysis, nil
	})
	if attempt.WAV != "" {
		step.LedgerWAV, step.Published = attempt.WAV, true
	}
	return err
}

func (request DuplexRequest) selection() DuplexSelection {
	return DuplexSelection{
		InputDeviceID: request.InputDeviceID, OutputDeviceID: request.OutputDeviceID,
		InputChannels: request.InputChannels, OutputChannels: request.OutputChannels, SampleRate: request.SampleRate,
	}
}

func (selection DuplexSelection) matches(other DuplexSelection) bool {
	return selection.InputDeviceID == other.InputDeviceID && selection.OutputDeviceID == other.OutputDeviceID &&
		selection.SampleRate == other.SampleRate && slices.Equal(selection.InputChannels, other.InputChannels) &&
		slices.Equal(selection.OutputChannels, other.OutputChannels)
}

func (r *DuplexRunner) resolveSelection(selection DuplexSelection) (DuplexSelection, Device, transport.OutputDevice, error) {
	device, rate, channels, err := resolveInput(r.input.Discover(), Settings{
		DeviceID: selection.InputDeviceID, SampleRate: selection.SampleRate, Channels: selection.InputChannels,
	})
	if err != nil {
		return selection, device, transport.OutputDevice{}, err
	}
	// Both selected UIDs stay fixed, even when the system defaults change.
	outDevice, err := transport.ResolveOutput(r.output.Discover(), selection.OutputDeviceID)
	if err != nil {
		return selection, device, outDevice, err
	}
	selection.InputDeviceID, selection.OutputDeviceID = device.ID, outDevice.ID
	selection.InputChannels, selection.SampleRate = channels, rate
	return selection, device, outDevice, nil
}

func invalidDuplexRequest(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return jobs.WithCode(jobs.InvalidBatch, err)
}
