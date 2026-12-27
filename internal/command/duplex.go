package command

import (
	"context"
	"io"

	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/recording"
	"github.com/asari194617/audacity-tools/internal/transport"
)

func (app App) runDuplex(ctx context.Context, args []string, in io.Reader, out, diagnostics io.Writer,
	input recording.TimedBackend, output transport.OutputBackend) int {
	if len(args) > 1 {
		return inputError(diagnostics, "duplex accepts one manifest path or stdin")
	}
	request, err := loadManifest[recording.DuplexRequest](ctx, args, in)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		result := recording.DuplexResult{Outcome: jobs.NewOutcome(err), Steps: []recording.DuplexStepResult{}}
		return writeJSON(out, diagnostics, result, batchExit(result.Status))
	}
	result, _ := recording.NewDuplexRunner(app.Audio, input, output).Run(ctx, request)
	return writeJSON(out, diagnostics, result, batchExit(result.Status))
}

func (app App) verifyDuplexCapture(ctx context.Context, args []string, in io.Reader, out, diagnostics io.Writer) int {
	if len(args) > 1 {
		return inputError(diagnostics, "verify-duplex-capture accepts one manifest path or stdin")
	}
	request, err := loadManifest[recording.CaptureVerificationRequest](ctx, args, in)
	if ctx.Err() != nil {
		return executionError(diagnostics, ctx.Err())
	}
	if err != nil {
		if jobs.NewOutcome(err).ErrorCode == jobs.InvalidBatch {
			return inputError(diagnostics, err.Error())
		}
		return executionError(diagnostics, err)
	}
	result, err := recording.VerifyDuplexCapture(ctx, app.Audio, request)
	return inspectionResult(out, diagnostics, result, err)
}
