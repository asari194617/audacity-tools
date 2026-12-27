package server_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/asari194617/audacity-tools/internal/audio"
	"github.com/asari194617/audacity-tools/internal/command"
	"github.com/asari194617/audacity-tools/internal/filescope"
	"github.com/asari194617/audacity-tools/internal/jobs"
	"github.com/asari194617/audacity-tools/internal/projects"
	"github.com/asari194617/audacity-tools/internal/recording"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDuplexVerificationReadOnlyCLIParity(t *testing.T) {
	root := t.TempDir()
	input := filepath.Join(root, "capture.wav")
	data, err := os.ReadFile("../../testdata/wavs/stereo-pcm16.wav")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	policy, err := filescope.New([]string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	app := command.App{Audio: audio.NewEngineWithScope(policy), Projects: projects.NewEngine("")}
	conn := connectTestClient(t, app, false)
	const name = "audacity_verify_duplex_capture"
	list, err := conn.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == name })
	if index < 0 {
		t.Fatal("verification tool requires file output")
	}
	annotations := list.Tools[index].Annotations
	if annotations == nil || !annotations.ReadOnlyHint || annotations.OpenWorldHint == nil || *annotations.OpenWorldHint {
		t.Fatal("missing read-only, local tool annotations", annotations)
	}

	start, end := int64(2205), int64(2207)
	firstTime, endTime := 0.1, 0.1+2.0/22050
	frequency := 3000.0
	request := recording.CaptureVerificationRequest{
		Path: input, FrequencyHz: &frequency,
		Step: recording.DuplexStepResult{
			Outcome: jobs.NewOutcome(nil), Output: input, Published: true,
			CapturedFrames: 2, StartFrame: &start, EndFrame: &end,
			Timing: &recording.StepTiming{
				PlaybackStartTargetSeconds: firstTime, CaptureTargetSeconds: firstTime,
				FirstCapturedSeconds: &firstTime, CaptureEndSeconds: &endTime, InputTimestampEstimated: true,
			},
		},
	}
	manifest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var out, diagnostics bytes.Buffer
	if code := app.Run(t.Context(), []string{"verify-duplex-capture", "-"}, bytes.NewReader(manifest), &out, &diagnostics); code != 0 {
		t.Fatalf("CLI exited %d: %s", code, &diagnostics)
	}
	result, err := conn.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: request})
	if err != nil || result.IsError {
		t.Fatal(result, err)
	}
	cli := decodeJSON[map[string]any](t, json.RawMessage(out.Bytes()))
	tool := decodeJSON[map[string]any](t, result.StructuredContent)
	if cli["frames"] != float64(2) || cli["clipped_samples"] != float64(0) || cli["input_timestamp_estimated"] != true ||
		!reflect.DeepEqual(cli, tool) {
		t.Fatalf("CLI = %v, MCP = %v", cli, tool)
	}

	request.Step.CapturedFrames++
	manifest, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := app.Run(t.Context(), []string{"verify-duplex-capture", "-"}, bytes.NewReader(manifest), &out, &diagnostics); code != 2 ||
		!strings.Contains(diagnostics.String(), "WAV frame count differs") {
		t.Fatalf("CLI accepted a mismatched frame count: exit %d, %s", code, &diagnostics)
	}
	request.Step.CapturedFrames--

	request.Path = filepath.Join(t.TempDir(), "outside.wav")
	request.Step.Output = request.Path
	result, err = conn.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: request})
	if err != nil || !result.IsError || len(result.Content) != 1 {
		t.Fatal("expected scope error", result, err)
	}
	item, ok := result.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(item.Text, "filesystem scope") || strings.Contains(item.Text, request.Path) {
		t.Fatal(result.Content)
	}
	if after, err := os.ReadFile(input); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("response WAV changed: %v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected output: %v, %v", entries, err)
	}
}
