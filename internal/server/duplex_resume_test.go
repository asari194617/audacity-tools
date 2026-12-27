package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/filescope"
	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/measurements"
	"github.com/asari194617/audacity-tools/internal/recording"
	"github.com/asari194617/audacity-tools/internal/transport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type duplexResumeAudio struct {
	consume func([]byte, time.Time, bool)
	started chan int64
	starts  int
}

type duplexResumeInput struct{ *duplexResumeAudio }
type duplexResumeOutput struct{ *duplexResumeAudio }

func (duplexResumeInput) Discover() recording.Inventory {
	return recording.Inventory{Available: true, Devices: []recording.Device{
		{ID: "input", InputChannels: 1, NominalSampleRate: 8000, Default: true},
	}}
}

func (b duplexResumeInput) OpenTimed(_ context.Context, _ recording.Device, _ int,
	consume func([]byte, time.Time, bool), _ func(error)) (recording.TimedSource, error) {
	b.consume = consume
	consume([]byte{0, 0}, time.Now(), false)
	return b, nil
}

func (duplexResumeInput) Pause() error      { return nil }
func (duplexResumeInput) Resume() error     { return nil }
func (duplexResumeInput) CheckRoute() error { return nil }
func (b duplexResumeInput) Close() error    { b.consume = nil; return nil }

func (duplexResumeOutput) Discover() transport.OutputInventory {
	return transport.OutputInventory{Available: true, Devices: []transport.OutputDevice{
		{ID: "wired", OutputChannels: 1, Default: true},
	}}
}

func (b duplexResumeOutput) Prepare(_ context.Context, source *audio.PlaybackSource, _ transport.OutputDevice, _ []int) (transport.Stimulus, error) {
	return duplexResumeStimulus{b.duplexResumeAudio, source.Frames()}, nil
}

type duplexResumeStimulus struct {
	*duplexResumeAudio
	frames int64
}

func (p duplexResumeStimulus) StartAt(at time.Time) error {
	// Two fixed periods of a half-scale 1 kHz tone at 8 kHz.
	tone := [...]int16{0, 11585, 16384, 11585, 0, -11585, -16384, -11585}
	pcm := make([]byte, 2*2*len(tone))
	for i := 0; i < len(pcm)/2; i++ {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(tone[i%len(tone)]))
	}
	if p.frames == 240 {
		// The third capture clips once at frame zero, where Hann has zero weight.
		binary.LittleEndian.PutUint16(pcm, 0x8000)
	}
	p.starts++
	if p.starts == 2 {
		// Provide half of point two's requested frames before the disconnect.
		pcm = pcm[:len(pcm)/2]
	}
	p.consume(pcm, at, p.starts == 1)
	p.started <- p.frames
	return nil
}

func (duplexResumeStimulus) Check() error { return nil }
func (duplexResumeStimulus) Close()       {}

func connectDuplexResume(t *testing.T, ctx context.Context, service *mcp.Server) (*mcp.ClientSession, net.Conn) {
	t.Helper()
	serverPeer, clientPeer := net.Pipe()
	t.Cleanup(func() {
		_ = clientPeer.Close()
		_ = serverPeer.Close()
	})
	if _, err := service.Connect(ctx, &mcp.IOTransport{Reader: serverPeer, Writer: serverPeer}, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "duplex caller", Version: "1"}, nil).
		Connect(ctx, &mcp.IOTransport{Reader: clientPeer, Writer: clientPeer}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client, clientPeer
}

func decodeDuplexMCPResult[T any](t *testing.T, response *mcp.CallToolResult) T {
	t.Helper()
	data, err := json.Marshal(response.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestDuplexMCPResumesFollowingDisconnectAndLostReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	inputDir, ledgerDir := t.TempDir(), t.TempDir()
	policy, err := filescope.New([]string{inputDir, ledgerDir}, []string{ledgerDir})
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	engine := audio.NewEngineWithScope(policy)
	planPath := filepath.Join(inputDir, "plan.json")
	plan := measurements.Plan{Version: measurements.Version}
	request := recording.DuplexRequest{LedgerDirectory: ledgerDir}
	for i := range 3 {
		id := fmt.Sprintf("point-%d", i+1)
		plan.Points = append(plan.Points, measurements.Point{MeasurementID: id, TargetFrequencyHz: 1000})
		stimulusPath := filepath.Join(inputDir, id+".wav")
		out, err := audio.NewEngine().PrepareRecordingOutput(stimulusPath)
		if err != nil {
			t.Fatal(err)
		}
		err = out.Publish(ctx, 8000, 1, make([]byte, 2*80*(i+1)))
		out.Close()
		if err != nil {
			t.Fatal(err)
		}
		request.Steps = append(request.Steps, recording.DuplexStep{
			Stimulus: stimulusPath, CaptureSeconds: .002, MeasurementID: id, AttemptID: "take-1",
		})
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, planJSON, 0600); err != nil {
		t.Fatal(err)
	}

	const run = "audacity_run_duplex"
	devices := &duplexResumeAudio{started: make(chan int64, 8)}
	service := mcp.NewServer(&mcp.Implementation{Name: "duplex resume test", Version: "1"}, nil)
	registerDuplexTools(service, engine, duplexResumeInput{devices}, duplexResumeOutput{devices}, Options{FileOutput: true}, false)
	registerMeasurementTools(service, engine, Options{FileOutput: true}, false)
	var loseReply atomic.Bool
	responseReady := make(chan struct{})
	handlerResult := make(chan mcp.Result, 4)
	service.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			call, ok := req.(*mcp.CallToolRequest)
			if ok && call.Params.Name == run {
				if loseReply.Swap(false) {
					// Close the pipe after the handler returns its result and
					// before the transport can send that result to the client.
					close(responseReady)
					<-ctx.Done()
				}
				handlerResult <- result
			}
			return result, err
		}
	})

	client, peer := connectDuplexResume(t, ctx, service)
	call := func(client *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
		t.Helper()
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || result.IsError {
			t.Fatalf("%s returned %+v, %v", name, result, err)
		}
		return result
	}
	call(client, "audacity_init_measurement_ledger", map[string]string{"directory": ledgerDir, "plan_path": planPath})
	start := func(client *mcp.ClientSession) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := client.CallTool(ctx, &mcp.CallToolParams{Name: run, Arguments: request})
			done <- err
		}()
		return done
	}
	waitForStep := func(frames int64, done <-chan error) {
		t.Helper()
		select {
		case actual := <-devices.started:
			if actual != frames {
				t.Fatalf("started stimulus with %d frames, want %d", actual, frames)
			}
		case err := <-done:
			t.Fatalf("duplex call returned before starting stimulus with %d frames: %v", frames, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	disconnect := func(peer net.Conn, done <-chan error) *mcp.CallToolResult {
		t.Helper()
		if err := peer.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("disconnected caller received a reply")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case result := <-handlerResult:
			reply, ok := result.(*mcp.CallToolResult)
			if !ok || reply.IsError {
				t.Fatalf("duplex handler result = %+v", result)
			}
			return reply
		case <-ctx.Done():
			t.Fatal("duplex handler did not stop on disconnect")
			return nil
		}
	}
	history := func(client *mcp.ClientSession, counts ...int) []measurements.Attempt {
		t.Helper()
		var attempts []measurements.Attempt
		for i, count := range counts {
			response := call(client, "audacity_measurement_ledger_history", map[string]string{
				"directory": ledgerDir, "measurement_id": plan.Points[i].MeasurementID,
			})
			value := decodeDuplexMCPResult[measurements.HistoryResult](t, response)
			if len(value.Attempts) != count || value.Summary.AttemptCount != count {
				t.Fatalf("point %d history = %+v, want %d attempts", i+1, value, count)
			}
			attempts = append(attempts, value.Attempts...)
		}
		wavs, err := filepath.Glob(filepath.Join(ledgerDir, "*.wav"))
		if err != nil || len(wavs) != len(attempts) {
			t.Fatalf("ledger WAVs = %v, %v, want %d", wavs, err, len(attempts))
		}
		for _, attempt := range attempts {
			info, err := engine.ProbeWAV(ctx, filepath.Join(ledgerDir, attempt.WAV))
			if err != nil || info.Frames != 16 {
				t.Fatalf("point %s WAV = %+v, %v", attempt.MeasurementID, info, err)
			}
		}
		return attempts
	}

	done := start(client)
	waitForStep(80, done)
	waitForStep(160, done)
	partial := decodeDuplexMCPResult[recording.DuplexResult](t, disconnect(peer, done))
	if partial.Status != jobs.Partial || partial.StoppedAt == nil || *partial.StoppedAt != 1 || len(partial.Steps) != 2 ||
		!partial.Steps[0].Published || partial.Steps[1].ErrorCode != jobs.RequestCanceled ||
		partial.Steps[1].CapturedFrames != 8 || partial.Steps[1].Published || partial.Steps[1].LedgerWAV != "" {
		t.Fatalf("partial duplex result = %+v", partial)
	}

	client, peer = connectDuplexResume(t, ctx, service)
	first := history(client, 1, 0, 0)[0]
	loseReply.Store(true)
	done = start(client)
	waitForStep(160, done)
	waitForStep(240, done)
	select {
	case <-responseReady:
	case err := <-done:
		t.Fatalf("resumed duplex did not reach response delivery: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resumed := decodeDuplexMCPResult[recording.DuplexResult](t, disconnect(peer, done))
	if len(resumed.Steps) != 3 || !resumed.Steps[0].Replayed || resumed.Steps[1].Replayed || resumed.Steps[2].Replayed {
		t.Fatalf("resumed duplex result = %+v", resumed)
	}

	client, _ = connectDuplexResume(t, ctx, service)
	attempts := history(client, 1, 1, 1)
	if attempts[0].WAV != first.WAV || !attempts[0].CapturedAt.Equal(first.CapturedAt) {
		t.Fatalf("initial capture changed across resume: before %+v, after %+v", first, attempts[0])
	}
	result := decodeDuplexMCPResult[recording.DuplexResult](t, call(client, run, request))
	if result.Status != jobs.Succeeded || result.StoppedAt != nil || len(result.Steps) != 3 {
		t.Fatalf("replayed duplex result = %+v", result)
	}
	for i, step := range result.Steps {
		attempt := attempts[i]
		if step.Index != i || step.MeasurementID != attempt.MeasurementID || step.AttemptID != attempt.AttemptID ||
			!step.Replayed || !step.Published || step.CapturedFrames != 16 || step.LedgerWAV != attempt.WAV ||
			step.Verification == nil || step.Timing == nil || step.Timing.InputTimestampEstimated != (i == 0) {
			t.Fatalf("replayed step %d = %+v", i, step)
		}
		verification := step.Verification
		var clips int64
		if i == 2 {
			clips = 1
		}
		frequencies := verification.Frequency.Measurements
		if verification.Frames != 16 || verification.SampleRate != 8000 || verification.Channels != 1 ||
			verification.InputTimestampEstimated != (i == 0) || verification.ClippedSamples != clips ||
			len(frequencies) != 1 || frequencies[0].FrequencyHz != 1000 || math.Abs(frequencies[0].MeanAmplitude-.5) > .0001 {
			t.Fatalf("replayed verification %d = %+v", i, verification)
		}
	}
	select {
	case frames := <-devices.started:
		t.Fatalf("replaying the completed request started a %d-frame stimulus", frames)
	default:
	}
	history(client, 1, 1, 1)
}
