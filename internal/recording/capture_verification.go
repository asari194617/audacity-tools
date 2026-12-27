package recording

import (
	"context"
	"errors"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/jobs"
)

type CaptureVerificationRequest struct {
	Path        string           `json:"path" jsonschema:"Path to the saved response WAV. Use an absolute path for MCP."`
	FrequencyHz *float64         `json:"frequency_hz" jsonschema:"Frequency to check in Hz, from DC through Nyquist."`
	Step        DuplexStepResult `json:"step" jsonschema:"One successful published step from the duplex result."`
}

type CaptureVerification struct {
	audio.CapturedWAVMetrics
	InputTimestampEstimated bool `json:"input_timestamp_estimated"`
}

func VerifyDuplexCapture(ctx context.Context, engine *audio.Engine, request CaptureVerificationRequest) (CaptureVerification, error) {
	if request.Step.Status != jobs.Succeeded || !request.Step.Published {
		return CaptureVerification{}, jobs.WithCode(jobs.InvalidJob, errors.New("step must be a successful published duplex capture"))
	}
	if request.FrequencyHz == nil {
		return CaptureVerification{}, jobs.WithCode(jobs.InvalidJob, errors.New("frequency_hz is required"))
	}
	metrics, err := engine.VerifyCapturedWAV(ctx, request.Path, *request.FrequencyHz)
	if err != nil {
		return CaptureVerification{}, err
	}
	return verifyCaptureFrames(request.Step, metrics)
}

func verifyCaptureFrames(step DuplexStepResult, metrics audio.CapturedWAVMetrics) (CaptureVerification, error) {
	if step.CapturedFrames != metrics.Frames || step.StartFrame == nil || step.EndFrame == nil ||
		*step.StartFrame < 0 || *step.EndFrame < *step.StartFrame || *step.EndFrame-*step.StartFrame != metrics.Frames {
		return CaptureVerification{}, jobs.WithCode(jobs.InvalidJob, errors.New("WAV frame count differs from the duplex capture bounds"))
	}
	if step.Timing == nil || step.Timing.FirstCapturedSeconds == nil || step.Timing.CaptureEndSeconds == nil {
		return CaptureVerification{}, jobs.WithCode(jobs.InvalidJob, errors.New("step is missing the captured input timing"))
	}
	return CaptureVerification{CapturedWAVMetrics: metrics, InputTimestampEstimated: step.Timing.InputTimestampEstimated}, nil
}
