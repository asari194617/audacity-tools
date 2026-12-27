//go:build darwin || linux

package recording

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/filescope"
	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/measurements"
)

func newDuplexTestLedger(t *testing.T) (measurements.Ledger, string) {
	t.Helper()
	ledger, dir := measurements.Ledger{}, t.TempDir()
	plan := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(plan, []byte(`{"version":1,"points":[
		{"measurement_id":"first","target_frequency_hz":1000},
		{"measurement_id":"second","target_frequency_hz":1200},
		{"measurement_id":"third","target_frequency_hz":1400}
	]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Init(t.Context(), dir, plan); err != nil {
		t.Fatal(err)
	}
	return ledger, dir
}

func TestDuplexLedgerCancelsResumesAndRetakes(t *testing.T) {
	engine := audio.NewEngine()
	ledger, dir := newDuplexTestLedger(t)
	path := stimulusWAV(t, engine, filepath.Join(t.TempDir(), "stimulus.wav"), 8000)
	request := duplexRequest(path,
		DuplexStep{MeasurementID: "first", AttemptID: "original", CaptureSeconds: .0005},
		DuplexStep{MeasurementID: "second", AttemptID: "original", CaptureSeconds: .0005},
		DuplexStep{MeasurementID: "third", AttemptID: "original", CaptureSeconds: .0005})
	request.LedgerDirectory = dir

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := &duplexFixture{t: t}
	runner := NewDuplexRunner(engine, duplexInput{fixture}, duplexOutput{fixture})
	fixture.onPlayback = func(step int, at time.Time) error {
		if step == 1 {
			concurrent := NewDuplexRunner(engine, duplexInput{fixture}, duplexOutput{fixture})
			if _, err := concurrent.Run(t.Context(), request); err == nil || !strings.Contains(err.Error(), "using this measurement ledger") {
				t.Fatalf("concurrent capture was not refused: %v", err)
			}
			fixture.consume(pcm(0, 0, 0, 8192, 0, 0, 0, -8192), at, false)
		} else {
			fixture.consume(pcm(0, 123), at, true)
			cancel()
		}
		return nil
	}
	result, err := runner.Run(ctx, request)
	if !errors.Is(err, context.Canceled) || result.Status != jobs.Partial || result.StoppedAt == nil || *result.StoppedAt != 1 || len(result.Steps) != 2 {
		t.Fatalf("canceled run: %+v, %v", result, err)
	}
	first := result.Steps[0]
	if !first.Published || first.Verification == nil || first.Verification.Frames != 4 || first.Verification.InputTimestampEstimated ||
		result.Steps[1].CapturedFrames != 1 || result.Steps[1].Published || result.Steps[1].LedgerWAV != "" {
		t.Fatalf("canceled steps: %+v", result.Steps)
	}
	wavs, err := filepath.Glob(filepath.Join(dir, "*.wav"))
	if err != nil || len(wavs) != 1 || filepath.Base(wavs[0]) != first.LedgerWAV {
		t.Fatalf("published WAVs after cancellation: %v, %v", wavs, err)
	}

	// Simulate a new CLI process by replacing the runner and its backends.
	resumed := &duplexFixture{t: t}
	resumed.onPlayback = func(_ int, at time.Time) error {
		resumed.consume(pcm(0, 0, 0, -32768, 0, 0, 0, 0), at, true)
		return nil
	}
	retry := NewDuplexRunner(engine, duplexInput{resumed}, duplexOutput{resumed})
	result, err = retry.Run(t.Context(), request)
	if err != nil || result.Status != jobs.Succeeded || len(result.Steps) != 3 || resumed.played != 2 || resumed.opened != 2 {
		t.Fatalf("resumed run: %+v, %v; played %d", result, err, resumed.played)
	}
	replayed := result.Steps[0]
	replayed.Replayed = false
	if !result.Steps[0].Replayed || !reflect.DeepEqual(replayed, first) {
		t.Fatalf("first step changed on replay: got %+v want %+v", replayed, first)
	}
	for _, step := range result.Steps[1:] {
		if step.Replayed || !step.Published || step.Verification == nil || step.Verification.ClippedSamples != 1 || !step.Verification.InputTimestampEstimated {
			t.Fatalf("resumed step: %+v", step)
		}
	}
	for _, point := range request.Steps {
		history, err := ledger.History(t.Context(), dir, point.MeasurementID, measurements.Page{Limit: 10})
		if err != nil || history.Summary.AttemptCount != 1 || len(history.Attempts) != 1 {
			t.Fatalf("history for %s: %+v, %v", point.MeasurementID, history, err)
		}
	}

	request.Steps = request.Steps[:1]
	request.Steps[0].SettlingSeconds = .01
	if result, err := retry.Run(t.Context(), request); err == nil || result.Status != jobs.Invalid || resumed.played != 2 {
		t.Fatalf("changed recipe reused attempt: %+v, %v", result, err)
	}
	request.Steps[0].AttemptID = "retake"
	request.Steps[0].SettlingSeconds = 0
	result, err = retry.Run(t.Context(), request)
	if err != nil || len(result.Steps) != 1 || result.Steps[0].Replayed || resumed.played != 3 || result.Steps[0].LedgerWAV == first.LedgerWAV {
		t.Fatalf("retake: %+v, %v", result, err)
	}
	history, err := ledger.History(t.Context(), dir, "first", measurements.Page{Limit: 10})
	if err != nil || history.Summary.AttemptCount != 2 || len(history.Attempts) != 2 ||
		history.Attempts[0].AttemptID != "retake" || history.Attempts[0].Analysis.Status != "flagged" || history.Attempts[1].WAV != first.LedgerWAV {
		t.Fatalf("retake history: %+v, %v", history, err)
	}
}

func TestDuplexLedgerRequiresBothFilesystemGrants(t *testing.T) {
	_, dir := newDuplexTestLedger(t)
	other := t.TempDir()
	for _, roots := range [][2]string{{dir, other}, {other, dir}} {
		policy, err := filescope.New([]string{roots[0]}, []string{roots[1]})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(policy.Close)
		runner := NewDuplexRunner(audio.NewEngineWithScope(policy), nil, nil)
		request := DuplexRequest{LedgerDirectory: dir, Steps: []DuplexStep{{MeasurementID: "first", AttemptID: "capture"}}}
		if _, err := runner.Run(t.Context(), request); !errors.Is(err, filescope.ErrOutsideRoots) {
			t.Fatalf("expected a scope error without accessing hardware, got %v", err)
		}
	}
}
