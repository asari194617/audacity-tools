package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/asari194617/audacity-tools/internal/batchrun"
	"github.com/asari194617/audacity-tools/internal/jobs"
)

const maxCaptureWAVDataBytes = 128 << 20

// CapturedWAVMetrics describes the entire response and its first frequency window.
type CapturedWAVMetrics struct {
	Frames         int64           `json:"frames"`
	SampleRate     int             `json:"sample_rate"`
	Channels       int             `json:"channels"`
	ClippedSamples int64           `json:"clipped_samples" jsonschema:"Samples at or above absolute full scale across all frames and channels."`
	Frequency      FrequencyResult `json:"frequency" jsonschema:"One Hann window from WAV frame zero through at most 65,536 frames, measured in every WAV channel."`
}

// VerifyCapturedWAV reads a response opened under the engine's input policy.
func (e *Engine) VerifyCapturedWAV(ctx context.Context, path string, frequencyHz float64) (CapturedWAVMetrics, error) {
	return batchrun.WithSlot(ctx, e.slots, func(ctx context.Context) (CapturedWAVMetrics, error) {
		ctx, cancel := context.WithTimeout(ctx, e.jobTimeout)
		defer cancel()
		file, w, err := e.openWAV(ctx, path)
		if err != nil {
			return CapturedWAVMetrics{}, err
		}
		defer file.Close()
		return verifyCapturedWAV(ctx, file, w, frequencyHz)
	})
}

// VerifyCapturedWAV verifies an already opened response, positioned at the
// start of its WAV header. Its caller owns the input and its access policy.
func VerifyCapturedWAV(ctx context.Context, file io.ReadSeeker, size int64, frequencyHz float64) (CapturedWAVMetrics, error) {
	w, err := readWaveContext(ctx, file, size)
	if err != nil {
		return CapturedWAVMetrics{}, jobs.WithCode(jobs.InvalidWAV, wavReadWriteError(err))
	}
	return verifyCapturedWAV(ctx, file, w, frequencyHz)
}

func verifyCapturedWAV(ctx context.Context, file io.ReadSeeker, w wave, frequencyHz float64) (CapturedWAVMetrics, error) {
	frames := w.frames()
	if frames < 2 || w.channels > 2 || w.dataSize > maxCaptureWAVDataBytes {
		return CapturedWAVMetrics{}, jobs.WithCode(jobs.InvalidJob, errors.New("verification requires a mono or stereo WAV with at least two frames and no more than 128 MiB of audio data"))
	}
	if !finite(frequencyHz) || frequencyHz < 0 || frequencyHz > float64(w.rate)/2 {
		return CapturedWAVMetrics{}, jobs.WithCode(jobs.InvalidJob, fmt.Errorf("frequency_hz must be finite and between zero and the WAV's Nyquist frequency (%g Hz)", float64(w.rate)/2))
	}
	windowFrames := min(frames, MaxFrequencyWindowFrames)
	plan := frequencyWindowPlan{frames: int(windowFrames), count: 1, hop: windowFrames, window: "hann"}
	request := FrequencyRequest{FrequenciesHz: []float64{frequencyHz}}
	channels := []int{0, 1}[:w.channels]
	result, err := measureFrequencyWindows(ctx, request, plan, channels, file, w, nil, wave{})
	if err != nil {
		return CapturedWAVMetrics{}, err
	}
	var clippedSamples int64
	for _, measurement := range result.Measurements {
		clippedSamples += measurement.Windows[0].ClippedSamples
	}
	// The first window has already been counted. Scan the remaining frames
	// in small blocks to report clipping across long responses.
	if frames > windowFrames {
		w.dataSize -= windowFrames * int64(w.frameBytes())
		if err := scanSamples(ctx, file, w, func(_ wave, _ int64, samples []float64) error {
			for _, sample := range samples {
				if math.Abs(sample) >= 1 {
					clippedSamples++
				}
			}
			return nil
		}); err != nil {
			return CapturedWAVMetrics{}, err
		}
	}
	return CapturedWAVMetrics{
		Frames: frames, SampleRate: w.rate, Channels: w.channels, ClippedSamples: clippedSamples, Frequency: result,
	}, nil
}
