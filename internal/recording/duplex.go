package recording

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/measurements"
	"github.com/asari194617/audacity-tools/internal/transport"
)

const (
	MaxDuplexSteps             = 64
	MaxSettlingSeconds         = 60
	playbackSchedulingLeadTime = 100 * time.Millisecond
	devicePollInterval         = 20 * time.Millisecond
)

// TimedBackend starts the same selected input used by ordinary recording.
// Each callback supplies a host-clock time for the packet's first input frame.
type TimedBackend interface {
	Discover() Inventory
	OpenTimed(context.Context, Device, int, func([]byte, time.Time, bool), func(error)) (TimedSource, error)
}

type TimedSource interface {
	Source
	// CheckRoute verifies that capture is still bound to the selected input.
	CheckRoute() error
}

type DuplexRequest struct {
	transport.OutputSettings
	InputDeviceID   string       `json:"input_device_id,omitempty" jsonschema:"CoreAudio input UID. Omit for the default input."`
	InputChannels   []int        `json:"input_channels,omitempty" jsonschema:"One or two distinct zero-based device channels in response WAV order. Defaults to [0]."`
	SampleRate      int          `json:"sample_rate_hz,omitempty" jsonschema:"Capture rate, or the selected input's nominal rate when omitted."`
	LedgerDirectory string       `json:"ledger_directory,omitempty" jsonschema:"Existing measurement ledger directory. Requires read and output access. Omit for ordinary duplex capture."`
	Steps           []DuplexStep `json:"steps" jsonschema:"Ordered list of one to 64 stimulus and response steps."`
}

type DuplexStep struct {
	MeasurementID   string  `json:"measurement_id,omitempty" jsonschema:"Planned point ID when using a ledger."`
	AttemptID       string  `json:"attempt_id,omitempty" jsonschema:"Stable attempt ID within the point. Reuse on retry or use a new ID for a retake."`
	Stimulus        string  `json:"stimulus" jsonschema:"Path to a mono or stereo stimulus WAV that covers settling plus capture."`
	SettlingSeconds float64 `json:"settling_seconds,omitempty" jsonschema:"Seconds between scheduled playback onset and the capture window. Defaults to zero."`
	CaptureSeconds  float64 `json:"capture_seconds" jsonschema:"Duration of steady-state capture in seconds, rounded to the nearest input frame."`
	Output          string  `json:"output,omitempty" jsonschema:"Optional new PCM16 WAV destination for the steady-state response."`
}

type StepTiming struct {
	InputArmedSeconds          float64  `json:"input_armed_seconds"`
	PlaybackStartTargetSeconds float64  `json:"playback_start_target_seconds"`
	CaptureTargetSeconds       float64  `json:"capture_target_seconds"`
	FirstCapturedSeconds       *float64 `json:"first_captured_seconds,omitempty"`
	CaptureEndSeconds          *float64 `json:"capture_end_seconds,omitempty"`
	InputTimestampEstimated    bool     `json:"input_timestamp_estimated"`
}

type DuplexStepResult struct {
	jobs.Outcome
	Index          int                  `json:"index"`
	Output         string               `json:"output,omitempty"`
	Published      bool                 `json:"published,omitempty"`
	CapturedFrames int64                `json:"captured_frames"`
	StartFrame     *int64               `json:"start_frame,omitempty"`
	EndFrame       *int64               `json:"end_frame,omitempty"`
	Timing         *StepTiming          `json:"timing,omitempty"`
	MeasurementID  string               `json:"measurement_id,omitempty"`
	AttemptID      string               `json:"attempt_id,omitempty"`
	LedgerWAV      string               `json:"ledger_wav,omitempty" jsonschema:"Published response filename relative to the ledger directory."`
	Replayed       bool                 `json:"replayed,omitempty" jsonschema:"The response was loaded from an existing ledger attempt."`
	Verification   *CaptureVerification `json:"verification,omitempty"`
}

type DuplexSelection struct {
	InputDeviceID  string `json:"input_device_id,omitempty"`
	OutputDeviceID string `json:"output_device_id,omitempty"`
	InputChannels  []int  `json:"input_channels,omitempty"`
	OutputChannels []int  `json:"output_channels,omitempty"`
	SampleRate     int    `json:"sample_rate_hz,omitempty"`
}

type DuplexResult struct {
	jobs.Outcome
	DuplexSelection
	StepCount int                `json:"step_count"`
	StoppedAt *int               `json:"stopped_at,omitempty"`
	Steps     []DuplexStepResult `json:"steps"`
}

type DuplexRunner struct {
	mu     sync.Mutex
	engine *audio.Engine
	input  TimedBackend
	output transport.OutputBackend
}

func NewDuplexRunner(engine *audio.Engine, input TimedBackend, output transport.OutputBackend) *DuplexRunner {
	return &DuplexRunner{engine: engine, input: input, output: output}
}

func (r *DuplexRunner) Run(ctx context.Context, request DuplexRequest) (DuplexResult, error) {
	result := DuplexResult{StepCount: len(request.Steps), Steps: []DuplexStepResult{}}
	if !r.mu.TryLock() {
		return duplexFailure(result, errors.New("another duplex sequence is running"))
	}
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return duplexFailure(result, err)
	}
	if len(request.Steps) == 0 || len(request.Steps) > MaxDuplexSteps {
		return duplexFailure(result, jobs.WithCode(jobs.InvalidBatch, fmt.Errorf("steps must contain between one and %d entries", MaxDuplexSteps)))
	}
	var run *measurements.CaptureRun
	captures := make([]preparedCapture, len(request.Steps))
	selection := request.selection()
	if request.LedgerDirectory != "" {
		ledger := measurements.Ledger{Policy: r.engine.FilesystemPolicy()}
		var err error
		run, err = ledger.OpenCaptureRun(ctx, request.LedgerDirectory)
		if err != nil {
			return duplexFailure(result, err)
		}
		defer run.Close()
		var previous *DuplexSelection
		captures, previous, err = prepareDuplexCaptures(ctx, run, request)
		if err != nil {
			return duplexFailure(result, invalidDuplexRequest(err))
		}
		if previous != nil {
			selection = *previous
			result.DuplexSelection = selection
		}
	} else {
		for _, step := range request.Steps {
			if step.MeasurementID != "" || step.AttemptID != "" {
				return duplexFailure(result, invalidDuplexRequest(errors.New("measurement_id and attempt_id require ledger_directory")))
			}
		}
	}

	var inputDevice Device
	var outputDevice transport.OutputDevice
	if run == nil {
		// Preserve the ordinary duplex response on device discovery failure.
		var err error
		selection, inputDevice, outputDevice, err = r.resolveSelection(selection)
		if err != nil {
			return duplexFailure(result, err)
		}
		result.DuplexSelection = selection
	}
	for index, step := range request.Steps {
		capture := captures[index]
		stepResult := DuplexStepResult{Output: step.Output, MeasurementID: step.MeasurementID, AttemptID: step.AttemptID}
		err := ctx.Err()
		if err == nil {
			switch {
			case capture.previous != nil:
				stepResult = *capture.previous
			default:
				if inputDevice.ID == "" {
					selection, inputDevice, outputDevice, err = r.resolveSelection(selection)
					if err == nil {
						result.DuplexSelection = selection
					}
				}
				if err == nil {
					stepResult, err = r.runStep(ctx, step, inputDevice, outputDevice, selection, run, capture.slot)
				}
			}
		}
		stepResult.Index, stepResult.Outcome = index, jobs.NewOutcome(err)
		result.Steps = append(result.Steps, stepResult)
		if err != nil {
			result.StoppedAt = &result.Steps[index].Index
			return duplexFailure(result, err)
		}
	}
	result.Outcome = jobs.NewOutcome(nil)
	return result, nil
}

func duplexFailure(result DuplexResult, err error) (DuplexResult, error) {
	result.Outcome = jobs.NewOutcome(err)
	if len(result.Steps) > 1 || (len(result.Steps) == 1 && result.Steps[0].Published && result.Steps[0].LedgerWAV != "") {
		result.Status = jobs.Partial
	}
	return result, err
}

func (r *DuplexRunner) runStep(ctx context.Context, step DuplexStep, input Device, output transport.OutputDevice,
	selection DuplexSelection, run *measurements.CaptureRun, slot measurements.CaptureSlot) (result DuplexStepResult, err error) {
	rate, inputChannels, outputChannels := selection.SampleRate, selection.InputChannels, selection.OutputChannels
	origin := time.Now()
	result.Output, result.MeasurementID, result.AttemptID = step.Output, step.MeasurementID, step.AttemptID
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !finite(step.SettlingSeconds) || step.SettlingSeconds < 0 || step.SettlingSeconds > MaxSettlingSeconds ||
		!finite(step.CaptureSeconds) || step.CaptureSeconds <= 0 || step.CaptureSeconds > MaxDurationSeconds {
		return result, jobs.WithCode(jobs.InvalidJob, fmt.Errorf("settling_seconds must be in [0, %d] and capture_seconds in (0, %d]", MaxSettlingSeconds, MaxDurationSeconds))
	}
	frames := int64(math.Round(step.CaptureSeconds * float64(rate)))
	if frames < 1 {
		return result, jobs.WithCode(jobs.InvalidJob, errors.New("capture must contain at least one frame"))
	}
	var pcmBytes int
	if step.Output != "" || run != nil {
		overflow, size := bits.Mul64(uint64(frames), uint64(2*len(inputChannels)))
		if overflow != 0 || size > MaxPCMBytes {
			return result, jobs.WithCode(jobs.InvalidJob, errors.New("response PCM must fit in 128 MiB"))
		}
		pcmBytes = int(size)
	}
	if run != nil && (frames < 2 || slot.TargetFrequencyHz > float64(rate)/2) {
		return result, jobs.WithCode(jobs.InvalidJob, errors.New("ledger verification requires at least two frames and a target frequency at or below capture Nyquist"))
	}
	if !strings.EqualFold(filepath.Ext(step.Stimulus), ".wav") {
		return result, jobs.WithCode(jobs.InvalidJob, errors.New("stimulus must be a WAV path"))
	}
	stimulus, err := r.engine.LoadPlaybackWAV(ctx, step.Stimulus)
	if err != nil {
		return result, err
	}
	settling := time.Duration(step.SettlingSeconds * float64(time.Second))
	captureDuration := frameDuration(frames, rate)
	if frameDuration(stimulus.Frames(), stimulus.Rate()) < settling+captureDuration {
		return result, jobs.WithCode(jobs.InvalidJob, errors.New("stimulus WAV must cover the settling interval and the capture duration"))
	}
	if err := transport.ValidateOutputChannels(output, outputChannels, stimulus.Channels()); err != nil {
		return result, err
	}
	var destination *audio.RecordingOutput
	if step.Output != "" {
		destination, err = r.engine.PrepareRecordingOutput(step.Output)
		if err != nil {
			return result, err
		}
		defer destination.Close()
	}
	player, err := r.output.Prepare(ctx, stimulus, output, outputChannels)
	if err != nil {
		return result, err
	}
	defer func() {
		if player != nil {
			player.Close()
		}
	}()
	window := newCaptureWindow(input.InputChannels, inputChannels, rate, frames, pcmBytes)
	source, err := r.input.OpenTimed(ctx, input, rate, window.consume, window.fail)
	if err != nil {
		return result, err
	}
	window.inputOpened()
	defer func() {
		// Stop stimulus first on failure or cancellation, before closing input.
		if player != nil {
			player.Close()
			player = nil
		}
		if source != nil {
			if closeErr := source.Close(); err == nil {
				err = closeErr
			}
		}
		window.describe(&result, origin)
	}()
	if err := waitForWindow(ctx, window.armed, window, source, player, noInputTimeout); err != nil {
		return result, err
	}
	armed := time.Now()
	start := armed.Add(playbackSchedulingLeadTime)
	target := start.Add(settling)
	window.setTarget(target)
	result.Timing = &StepTiming{
		InputArmedSeconds: armed.Sub(origin).Seconds(), PlaybackStartTargetSeconds: start.Sub(origin).Seconds(),
		CaptureTargetSeconds: target.Sub(origin).Seconds(),
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := player.StartAt(start); err != nil {
		return result, err
	}
	deadline := target.Add(captureDuration).Add(noInputTimeout)
	if err := waitForWindow(ctx, window.ready, window, source, player, time.Until(deadline)); err != nil {
		return result, err
	}
	if err := player.Check(); err != nil {
		return result, err
	}
	if err := source.CheckRoute(); err != nil {
		return result, err
	}
	player.Close()
	player = nil
	err = source.Close()
	source = nil
	if err != nil {
		return result, err
	}
	if err := window.failure(); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if destination != nil {
		if err := destination.Publish(ctx, rate, len(inputChannels), window.buffer.data); err != nil {
			return result, err
		}
		result.Published = true
	}
	if run != nil {
		firstCaptured := window.describe(&result, origin)
		err = storeDuplexCapture(ctx, run, slot, selection, &result, firstCaptured, window.buffer.data)
		return result, err
	}
	return result, nil
}

func waitForWindow(ctx context.Context, reached <-chan struct{}, window *captureWindow, source TimedSource, player transport.Stimulus, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(devicePollInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := window.failure(); err != nil {
			return err
		}
		if err := player.Check(); err != nil {
			return err
		}
		if err := source.CheckRoute(); err != nil {
			return err
		}
		select {
		case <-reached:
			return nil
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("timed out waiting for the input capture window")
		case <-window.changed:
		case <-ticker.C:
		}
	}
}

// captureWindow counts every delivered input frame from arming. Only the first
// requested frames at or after the host-clock target are copied to the response.
type captureWindow struct {
	mu             sync.Mutex
	buffer         captureBuffer
	rate           int
	target         time.Time
	armed, ready   chan struct{}
	changed        chan struct{}
	received       int64
	firstFrame     int64
	first, end     time.Time
	lastPacket     time.Time
	timestampGuess bool
}

func newCaptureWindow(nativeChannels int, channels []int, rate int, frames int64, pcmBytes int) *captureWindow {
	return &captureWindow{
		buffer: captureBuffer{
			inputChannels: nativeChannels, channels: channels, maxFrames: frames,
			peak: make([]float64, len(channels)), rms: make([]float64, len(channels)),
			monitor: pcmBytes == 0, data: make([]byte, 0, pcmBytes),
		}, rate: rate, armed: make(chan struct{}), ready: make(chan struct{}), changed: make(chan struct{}, 1),
	}
}

// Opening native input can wait for the microphone permission prompt.
// Start the no-packet timeout once the input has actually opened.
func (w *captureWindow) inputOpened() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastPacket = time.Now()
}

func (w *captureWindow) notify() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *captureWindow) setTarget(target time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.target = target
}

func (w *captureWindow) consume(pcm []byte, at time.Time, estimated bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buffer.failure != nil || w.buffer.frames == w.buffer.maxFrames || len(pcm) == 0 {
		return
	}
	frameBytes := 2 * w.buffer.inputChannels
	if len(pcm)%frameBytes != 0 || at.IsZero() {
		w.buffer.fail(errors.New("input device returned an invalid timed PCM frame"))
		w.notify()
		return
	}
	if w.received == 0 {
		close(w.armed)
		w.notify()
	}
	w.lastPacket = time.Now()
	base := w.received
	packetFrames := int64(len(pcm) / frameBytes)
	w.received += packetFrames
	if w.target.IsZero() {
		return
	}
	var skip int64
	if w.buffer.frames == 0 && at.Before(w.target) {
		skip = int64(math.Ceil(w.target.Sub(at).Seconds() * float64(w.rate)))
		if skip >= packetFrames {
			return
		}
	}
	if w.buffer.frames == 0 {
		w.firstFrame = base + skip
		w.first = at.Add(frameDuration(skip, w.rate))
	}
	count := min(w.buffer.maxFrames-w.buffer.frames, packetFrames-skip)
	w.end = at.Add(frameDuration(skip+count, w.rate))
	w.timestampGuess = w.timestampGuess || estimated
	w.buffer.consume(pcm[skip*int64(frameBytes) : (skip+count)*int64(frameBytes)])
	if w.buffer.frames == w.buffer.maxFrames {
		close(w.ready)
		w.notify()
	}
}

func frameDuration(frames int64, rate int) time.Duration {
	return time.Duration(float64(frames) / float64(rate) * float64(time.Second))
}

func (w *captureWindow) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buffer.fail(err)
	w.notify()
}

func (w *captureWindow) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buffer.failure != nil {
		return w.buffer.failure
	}
	if w.buffer.frames != w.buffer.maxFrames && time.Since(w.lastPacket) > noInputTimeout {
		return errors.New("input device stopped delivering samples during duplex capture")
	}
	return nil
}

func (w *captureWindow) describe(result *DuplexStepResult, origin time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	result.CapturedFrames = w.buffer.frames
	if w.buffer.frames == 0 || result.Timing == nil {
		return time.Time{}
	}
	endFrame := w.firstFrame + w.buffer.frames
	result.StartFrame, result.EndFrame = &w.firstFrame, &endFrame
	first, end := w.first.Sub(origin).Seconds(), w.end.Sub(origin).Seconds()
	result.Timing.FirstCapturedSeconds, result.Timing.CaptureEndSeconds = &first, &end
	result.Timing.InputTimestampEstimated = w.timestampGuess
	return w.first
}
