package audio

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/asari194617/audacity-tools/internal/filescope"
	"github.com/asari194617/audacity-tools/internal/jobs"
)

func TestVerifyCapturedWAVMeasuresAmplitudeAndWholeFileClipping(t *testing.T) {
	const rate, frequencyHz, frames = 44100, 1004, MaxFrequencyWindowFrames + 2
	path := filepath.Join(t.TempDir(), "response.wav")
	samples := analysisSine(rate, frames, frequencyHz, .5, .125)
	samples[0] = 1 // The first Hann weight is zero; the raw sample still clips.
	samples[len(samples)-2], samples[len(samples)-1] = -1, 1.25
	makeWave(t, path, rate, 2, samples)

	engine := NewEngine()
	metrics, err := engine.VerifyCapturedWAV(t.Context(), path, frequencyHz)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Frames != frames || metrics.SampleRate != rate || metrics.Channels != 2 || metrics.ClippedSamples != 3 {
		t.Fatalf("verification metrics: %+v", metrics)
	}
	want, err := engine.MeasureFrequencyWAV(t.Context(), FrequencyRequest{
		Path: path, FrequenciesHz: []float64{frequencyHz}, FrameCount: MaxFrequencyWindowFrames,
	})
	if err != nil || !reflect.DeepEqual(metrics.Frequency, want) {
		t.Fatalf("frequency metrics differ from measure-frequency: %+v, %v", metrics.Frequency, err)
	}
	for channel, amplitude := range []float64{.5, .125} {
		measurement := metrics.Frequency.Measurements[channel]
		checkLevel(t, &measurement.MeanAmplitude, amplitude, 1e-5)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := VerifyCapturedWAV(t.Context(), bytes.NewReader(data), int64(len(data)), frequencyHz)
	if err != nil || !reflect.DeepEqual(opened, metrics) {
		t.Fatalf("opened WAV metrics differ from scoped path metrics: %+v, %v", opened, err)
	}
}

func TestVerifyCapturedWAVRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.wav")
	multichannel := filepath.Join(dir, "three-channels.wav")
	corrupted := filepath.Join(dir, "corrupted.wav")
	response := filepath.Join(dir, "response.wav")
	makeWave(t, short, 8000, 1, []float32{0})
	makeWave(t, multichannel, 8000, 3, make([]float32, 6))
	makeWave(t, corrupted, 8000, 1, append(make([]float32, MaxFrequencyWindowFrames), float32(math.NaN())))
	makeWave(t, response, 8000, 1, []float32{0, 1})
	policy, err := filescope.New([]string{dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	engine := NewEngineWithScope(policy)
	for _, test := range []struct {
		path string
		hz   float64
		code jobs.Code
	}{
		{short, 1000, jobs.InvalidJob},
		{multichannel, 1000, jobs.InvalidJob},
		{corrupted, 1000, jobs.InvalidWAV},
		{response, 4001, jobs.InvalidJob},
		{response, math.NaN(), jobs.InvalidJob},
		{filepath.Join(t.TempDir(), "outside.wav"), 1000, jobs.InputUnreadable},
	} {
		_, err := engine.VerifyCapturedWAV(t.Context(), test.path, test.hz)
		if outcome := jobs.NewOutcome(err); outcome.ErrorCode != test.code || strings.Contains(outcome.Error, test.path) {
			t.Errorf("verifying %s at %g Hz: got %+v, want %s", filepath.Base(test.path), test.hz, outcome, test.code)
		}
	}
	if metrics, err := engine.VerifyCapturedWAV(t.Context(), response, 4000); err != nil || metrics.Frames != 2 || metrics.ClippedSamples != 1 {
		t.Fatalf("short valid WAV at Nyquist: %+v, %v", metrics, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := engine.VerifyCapturedWAV(ctx, response, 1000); !errors.Is(err, context.Canceled) {
		t.Fatalf("verifying a WAV after cancellation: %v", err)
	}
}
