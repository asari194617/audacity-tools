# Stepped playback and capture

Use `audacity-cli duplex manifest.json` or `audacity_run_duplex` to play an
ordered sequence of supplied stimulus WAVs and measure the response on a
macOS audio input. The CLI also accepts `duplex -` to read a single JSON manifest
from standard input. The MCP tool requires `--enable-file-output`, scoped read
access to each stimulus, and scoped output access for any response WAV.
Starting a sequence activates the microphone or line input and the audio output.
macOS microphone authorization follows the same rules as
[headless recording](headless-recording.md).

The `v0.6.0` release can run ordinary duplex sequences. The
[ledger capture](#capture-into-a-measurement-ledger) and
[saved response verification](#verify-a-saved-response) sections require a
build from current `main`.

Discover device UIDs with `audacity-cli record-devices` and
`audacity-cli playback-devices`, or with `audacity_list_audio_inputs` and
`audacity_list_audio_outputs`. Omitting a device UID selects the corresponding
system default at the beginning of the sequence. Both resolved UIDs stay fixed
for the run. Losing either selected device stops the sequence and aborts the
current response.

```json
{
  "input_device_id": "measurement-mic-uid",
  "input_channels": [0],
  "sample_rate_hz": 48000,
  "output_device_id": "wired-output-uid",
  "output_channels": [2],
  "steps": [
    {
      "stimulus": "/audio/stimulus-250hz.wav",
      "settling_seconds": 0.25,
      "capture_seconds": 1,
      "output": "/measurements/response-250hz.wav"
    },
    {
      "stimulus": "/audio/stimulus-1000hz.wav",
      "settling_seconds": 0.5,
      "capture_seconds": 1,
      "output": "/measurements/response-1000hz.wav"
    }
  ]
}
```

An input selection contains one or two distinct zero-based channel indices,
in response order, and defaults to `[0]`. An output routing array has one
entry per stimulus channel in source order. The example sends mono stimuli to
the third channel on the wired interface. For a mix of mono and stereo steps,
omit the shared map to use the device's ordinary channel layout. The capture
rate defaults to the selected input's nominal rate.

Each step plays its WAV once. Supply a stimulus at least as long as the
settling period plus the capture duration rounded to the nearest input frame.
For physical loopback measurements, leave extra stimulus duration to account
for I/O latency and clock drift. A step may settle for up to 60 seconds and
capture for up to 600 seconds, subject to the 128 MiB capture limit for saved
PCM16. The sequence accepts up to 64 steps. An `output` is optional and must be a new
`.wav` path. The response WAV contains only the steady-state window, with its
first captured sample at WAV frame zero.

## Timing and frame bounds

Each step waits for the selected input to deliver samples before it schedules
output on the host clock. It then captures the first input frame at or after
the scheduled playback time plus the settling interval, and keeps the requested
number of frames rounded to the nearest input frame. `start_frame` is inclusive
and `end_frame` is exclusive, relative to the first input frame delivered for
that step. `captured_frames` is their difference. These indices count the input
stream; the response WAV starts at its own frame zero.

Timing fields are monotonic seconds relative to the beginning of that step's
work. `input_armed_seconds` marks readiness, `playback_start_target_seconds`
is the requested CoreAudio start, and `capture_target_seconds` is the requested
steady-state boundary. `first_captured_seconds` and `capture_end_seconds` time
the actual saved or selected input window using CoreAudio input timestamps.
`input_timestamp_estimated` indicates at least one block used an estimate from
callback delivery time and block length because the input had no host timestamp.

The playback target marks a host-clock scheduling request. The acoustic or
analog onset depends on output and input hardware buffering, device latency,
and the signal path. Separate devices also have independent sample clocks that
can drift. Use a loopback fixture to calibrate latency and confirm the steady
state for the intended device pair. These times provide alignment estimates
with finite hardware and scheduling error. Frame counts in the WAV remain exact.

## Stopping and recovering a run

The result includes `step_count` and one entry per attempted step, in order.
`stopped_at` is the zero-based index of the step that failed or was canceled.
Earlier completed outputs stay on disk. An interrupted step reports any capture
bounds obtained before it stopped, and its incomplete WAV is discarded. A
`partial` result means at least one earlier step completed. Resume with a
manifest containing only the remaining steps when running without a ledger.
Use new output paths where needed.

Cancel a CLI run with Ctrl-C or cancel the in-flight MCP call. Disconnecting
an MCP client also releases the active playback and capture, so files from
completed steps remain available even if the result cannot be delivered. While
measuring, keep the selected audio devices connected and leave the measurement
channels dedicated to the sequence.

## Capture into a measurement ledger

Initialize a [measurement ledger](measurement-ledger.md) with a planned
`measurement_id` and `target_frequency_hz` for each point. Set
`ledger_directory` in the duplex manifest and supply a `measurement_id`
and `attempt_id` for each step. The pair must be unique within the manifest.
For example, with `loopback-250` and `loopback-1000` in the plan:

```json
{
  "ledger_directory": "/measurements/ledger",
  "input_device_id": "measurement-mic-uid",
  "output_device_id": "wired-output-uid",
  "output_channels": [2],
  "steps": [
    {
      "measurement_id": "loopback-250",
      "attempt_id": "capture-1",
      "stimulus": "/audio/stimulus-250hz.wav",
      "settling_seconds": 0.25,
      "capture_seconds": 1
    },
    {
      "measurement_id": "loopback-1000",
      "attempt_id": "capture-1",
      "stimulus": "/audio/stimulus-1000hz.wav",
      "settling_seconds": 0.5,
      "capture_seconds": 1
    }
  ]
}
```

Omit each step's `output` in ledger mode. Each completed step returns
`ledger_wav`, the response filename relative to the ledger directory, and
`verification`, the WAV metrics and input timestamp estimate flag. The
ledger uses the point's planned frequency and records any clipping as a
flagged attempt. Captures with no clipped samples pass this check. Compare
the amplitude and timing with the fixture's own acceptance criteria.

Retry the same manifest after an interruption or a lost response. A saved
point and attempt pair returns its original WAV and verification with
`replayed: true`. The runner starts capture at the first unsaved pair, using
the resolved devices and input rate of the saved steps when present. Keep
the original requested routing and step settings on retry. For a deliberate
retake, use a fresh `attempt_id` for the point and keep its earlier attempts
available in ledger history. A flagged attempt can also be replayed or
retaken. The attempted step index and `stopped_at` refer to the manifest
submitted with the current request.

The MCP tool needs full-detail mode and `--enable-file-output`. With
configured filesystem roots, grant read access to the stimuli and both
read and output access to the existing ledger directory.

## Verify a saved response

To verify a response independently, give
`audacity-cli verify-duplex-capture [MANIFEST.json|-]` or the read-only
`audacity_verify_duplex_capture` tool the response WAV's `path`, the expected
`frequency_hz`, and the matching successful published `step` object from the
duplex result. For example, extract the first step of an ordinary duplex
result with `jq`:

```sh
jq '{path: .steps[0].output, frequency_hz: 250, step: .steps[0]}' \
  duplex-result.json | audacity-cli verify-duplex-capture -
```

For a ledger response, join the ledger directory and `ledger_wav` for
`path`. Use an absolute read-scoped path for MCP. The verifier compares
the WAV frame count with `captured_frames` and `end_frame - start_frame`,
and copies `input_timestamp_estimated` from the step's input timing.

The WAV must contain at least two frames in one or two channels and at most
128 MiB of audio data. The output reports the WAV's `frames`, `sample_rate`,
`channels`, and `clipped_samples` across all frames and channels. Its
`frequency` field uses the existing [measure-frequency](frequency-measurement.md)
result shape, with one Hann window over the first 65,536 WAV frames or the
entire response if shorter. Read the amplitude in `measurements[].windows[0].amplitude`
for the corresponding WAV channel. The window has its own clip count.

## Hardware acceptance checks

Issue [#118](https://github.com/asari194617/audacity-tools/issues/118)
requires a physical macOS fixture. The status of each check below is
**Untested** until a tester records the observed result and evidence.

### Set up the fixture

1. Connect a removable wired output interface, a separate loopback input
   that will stay connected during the disconnect test, and another output
   device. In System Settings, make the other output the system default.
   List the device UIDs and retain the results.

   ```sh
   audacity-cli playback-devices > playback-devices.json
   audacity-cli record-devices > record-devices.json
   ```

2. Connect the intended wired output channel to a line input at a level
   within both devices' operating range. Monitor the chosen output and the
   default output independently, for example with separate external meters
   or recorder channels. With the test idle, confirm the monitor on the
   default output can detect a known low-level signal played through that
   device, then stop that signal and record its idle level.
3. Prepare two mono WAVs with known tones, such as 250 Hz and 1,000 Hz.
   Use the example manifest above with the wired output UID, the zero-based
   index of the cabled output channel, the loopback input UID and channel,
   and new response paths. Use a supported input rate such as 48 kHz,
   distinct settling intervals such as 0.25 and 0.50 seconds, and one
   second of capture per step. Supply WAVs with extra duration beyond
   settling plus capture. Record the expected response levels and acceptable
   timestamp error for the fixture before running the checks.

### Verify routing and a two-step capture

Run the manifest and save its result and exit status.

```sh
audacity-cli duplex hardware-loopback.json > loopback-result.json
echo "$?"
```

- Confirm the wired output receives the two requested stimuli on the
  selected channel. Record what the independent default-output monitor
  sees while both tones play.
- Confirm both steps completed and each response contains the rounded
  requested capture frames, for example 48,000 for one second at 48 kHz.
  For each step, check that `end_frame - start_frame`,
  `captured_frames`, and the WAV's `frames` agree.
- For each step, check that `capture_target_seconds -
  playback_start_target_seconds` matches the requested settling interval
  within the timestamp precision. Compare the measured first capture and
  end times with the scheduled boundary and expected duration using the
  fixture's tolerance. Record `input_timestamp_estimated`.
- Probe and analyze both saved responses, substituting your fixture's
  paths and frequencies. Compare tone amplitude against the fixture's
  expected range and check that the intended frequency dominates the
  other stimulus frequency in each capture. Record the full WAV's clipped
  sample count.

```sh
audacity-cli probe response-250hz.wav
audacity-cli measure-frequency --frequency-hz 250 --frequency-hz 1000 \
  --channel 0 --frame-count 4096 response-250hz.wav
audacity-cli analyze response-250hz.wav
audacity-cli probe response-1000hz.wav
audacity-cli measure-frequency --frequency-hz 250 --frequency-hz 1000 \
  --channel 0 --frame-count 4096 response-1000hz.wav
audacity-cli analyze response-1000hz.wav
```

### Verify physical output removal

Copy the manifest to `hardware-disconnect.json` and use two new response
paths. Give step 2 a capture of several seconds and a WAV long enough to
cover it. Keep the loopback input and default output connected. Start the
sequence and keep monitoring the default output throughout the run and
after removal.

```sh
audacity-cli duplex hardware-disconnect.json > disconnect-result.json
echo "$?"
```

Once step 1's WAV exists and the step 2 tone is active on the selected
channel, physically disconnect the selected output interface from the Mac
so that its UID disappears. Save a fresh output inventory. Confirm that
the default-output monitor stays at its idle baseline without the step 2
tone. Check for a nonzero exit, a `partial` result with `stopped_at` equal to
`1`, and a step error reporting route loss. Confirm step 1's response can
still be probed and that no response exists at step 2's requested path.

### Hardware record

| Setup | Recorded value |
| --- | --- |
| Date, tester, macOS version and CLI version or commit | |
| Wired device UID and selected zero-based output channel | |
| System default output UID and monitor setup | |
| Loopback input UID, input channel, sample rate and wiring | |
| Stimulus paths, frequencies, levels and durations | |
| Expected response levels, timing tolerance and default monitor baseline | |

| Check | Status | Observations and evidence |
| --- | --- | --- |
| Selected wired routing | Untested | Selected channel level, default output levels and inventories |
| Two-step loopback | Untested | For each step, record frame bounds, WAV frames, target and measured times, timestamp estimation, measured amplitudes and clipping. Attach the result JSON and analysis output. |
| Physical output removal | Untested | Record removal point, exit status, step error, preserved and absent paths, inventory after removal and independent observation of default output. |
