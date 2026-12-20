package main

// Call-site integration tests: build the REAL binary and drive main()'s
// safety wiring end to end. buildRunPlan's own comment records why helper
// unit tests are not enough here — the defects live at the CALL SITES
// (review 2026-07-27 mutation-tested three reverts that left every unit test
// green while a built binary re-dispatched 224 recorded cells). The round-4
// review reproduced the same blindness for this round's two call-site
// behaviors: the drift guard firing before the -plan-only exit, and the
// output oracle opening only after the preflight and the guard.
//
// Zero-spend by construction, enforced on BOTH axes rather than asserted:
// EVERY intRun passes -orchestrate at a nonexistent path (so a run that
// passes the guard records spawn-error rows and dispatches nothing), and
// intRun pins MR_ORCH_STATE to a temp dir (so even an accidental dispatch
// could not touch the operator's real ledger or receipts). The plan-only
// cases relied on the plan-only early return alone — which is the very
// behavior they exist to pin, so a regression there would have dispatched
// through the REAL installed orchestrator against the REAL state dir
// (review round 4).

import (
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dmmdea/meta-router/internal/goldtask"
	"github.com/dmmdea/meta-router/internal/policyeval"
)

var (
	buildOnce sync.Once
	builtBin  string
	buildDir  string
	buildOut  string
	buildErr  error
)

// TestMain owns the build directory's lifetime: sync.Once means no single
// test can, and without it every suite run leaked a temp dir holding a
// multi-MB binary (review round 4).
func TestMain(m *testing.M) {
	// Fake-orchestrator mode: replayOne tests point orchBin at THIS test binary
	// and script its stdout + exit code through the environment, so the real
	// dispatch → decode → annotate → return path runs end to end with no lane
	// binary and no spend.
	// Pipe-holder mode: a git `ext::` remote helper that never answers and
	// never exits on its own — a child of the real git that inherits its
	// stderr, the WaitDelay scenario (a hook behaves the same way).
	if hold := os.Getenv("GOLDREPLAY_FAKE_HOLD"); hold != "" {
		// Hold the inherited pipe until the TEST releases it (it removes the
		// sentinel in cleanup), then announce the exit so the test can wait
		// for this process to be gone. A fixed sleep outlived the test
		// binary and made `go test` print a spurious unlinkat/Access-denied
		// on every run. The deadline is a leak stop, not the mechanism.
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(hold); os.IsNotExist(err) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.WriteFile(hold+".gone", []byte("x"), 0o644)
		os.Exit(0)
	}
	if fixture := os.Getenv("GOLDREPLAY_FAKE_ORCH_STDOUT"); fixture != "" {
		// Fake-VERIFIER mode: replayOne spawns the verifier with `-patch`,
		// which the orchestrator argv never carries. Scripted the same way.
		if hasArg(os.Args, "-patch") {
			// GOLDREPLAY_FAKE_VERIFY_EXPECT: the patch handed to the verifier
			// must contain this text, or the fake fails the way goldverify
			// would — so the worktree case proves the agent's edit actually
			// reached the verifier, not just that some diff did.
			if want := os.Getenv("GOLDREPLAY_FAKE_VERIFY_EXPECT"); want != "" {
				b, err := os.ReadFile(argAfter(os.Args, "-patch"))
				if err != nil || !strings.Contains(string(b), want) {
					fmt.Printf(`{"pass":false,"detail":"fake verifier: patch lacks %q (read err %v)"}`, want, err)
					os.Exit(1)
				}
			}
			fmt.Print(os.Getenv("GOLDREPLAY_FAKE_VERIFY_STDOUT"))
			code, err := strconv.Atoi(os.Getenv("GOLDREPLAY_FAKE_VERIFY_EXIT"))
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake verifier: bad GOLDREPLAY_FAKE_VERIFY_EXIT:", err)
				os.Exit(7)
			}
			os.Exit(code)
		}
		// A tool-enabled agent edits files IN PLACE: "name=content" written
		// into the -cwd the replay handed us, so the worktree capture path
		// runs for real (a real git, a real diff) with no lane binary. A
		// fixture write failure exits 7 loudly: swallowed, it would read as
		// "the agent printed nothing", a misleading diagnosis.
		if w := os.Getenv("GOLDREPLAY_FAKE_ORCH_WRITE"); w != "" {
			name, content, _ := strings.Cut(w, "=")
			// "hex:…" carries bytes an environment value cannot (NUL — the
			// Windows setenv rejects it), for binary fixtures.
			if h, ok := strings.CutPrefix(content, "hex:"); ok {
				b, err := hex.DecodeString(h)
				if err != nil {
					fmt.Fprintln(os.Stderr, "fake orchestrator: hex:", err)
					os.Exit(7)
				}
				content = string(b)
			}
			if cwd := argAfter(os.Args, "-cwd"); cwd != "" {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(cwd, name)), 0o755); err != nil {
					fmt.Fprintln(os.Stderr, "fake orchestrator: mkdir:", err)
					os.Exit(7)
				}
				if err := os.WriteFile(filepath.Join(cwd, name), []byte(content), 0o644); err != nil {
					fmt.Fprintln(os.Stderr, "fake orchestrator: write:", err)
					os.Exit(7)
				}
			}
		}
		// GOLDREPLAY_FAKE_ORCH_BREAK: the agent wrecks its own worktree
		// (removes the .git gitfile), so the capture's git fails — the
		// capture-failure hole at the replayOne seam.
		if os.Getenv("GOLDREPLAY_FAKE_ORCH_BREAK") != "" {
			if cwd := argAfter(os.Args, "-cwd"); cwd != "" {
				if err := os.Remove(filepath.Join(cwd, ".git")); err != nil {
					fmt.Fprintln(os.Stderr, "fake orchestrator: break:", err)
					os.Exit(7)
				}
			}
		}
		fmt.Print(fixture)
		if os.Getenv("GOLDREPLAY_FAKE_ORCH_EXIT") == "5" {
			os.Exit(5)
		}
		os.Exit(0)
	}
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

func hasArg(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

func argAfter(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func goldreplayBin(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mr-goldreplay-int-*")
		if err != nil {
			buildErr = err
			return
		}
		buildDir = dir
		bin := filepath.Join(dir, "mr-goldreplay-test.exe")
		// buildOut, never builtBin: overwriting a variable whose declared
		// meaning is a PATH with compiler stdout is a trap for the next reader.
		if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
			buildErr, buildOut = err, string(out)
			return
		}
		builtBin = bin
	})
	if buildErr != nil {
		t.Fatalf("go build: %v\n%s", buildErr, buildOut)
	}
	return builtBin
}

const intGoldset = `{"id":"T-01","class":"research","split":"tuning","repo":"meta-router","prompt":"p1","verify":{"kind":"pure","keys":[{"name":"k","pattern":"x"}]}}
{"id":"T-02","class":"research","split":"heldout","repo":"meta-router","prompt":"p2","verify":{"kind":"pure","keys":[{"name":"k","pattern":"x"}]}}
`

// intRun executes the built binary in a temp dir and returns exit code,
// stdout and stderr. The oracle and goldset paths are created per scenario.
func intRun(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(goldreplayBin(t), args...)
	cmd.Dir = dir
	// The orchestrator state is pinned to the run's own temp dir: no test
	// here may read or write the operator's real ledger, receipts or latches.
	cmd.Env = append(os.Environ(), "MR_ORCH_STATE="+filepath.Join(dir, "state"))
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run: %v", err)
		}
		code = ee.ExitCode()
	}
	return code, so.String(), se.String()
}

func intFixture(t *testing.T, oracleRows string) (dir, goldset, oracle string) {
	t.Helper()
	dir = t.TempDir()
	goldset = filepath.Join(dir, "goldset.jsonl")
	if err := os.WriteFile(goldset, []byte(intGoldset), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle = filepath.Join(dir, "oracle.jsonl")
	if oracleRows != "" {
		if err := os.WriteFile(oracle, []byte(oracleRows), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, goldset, oracle
}

const legacyLocalRows = `{"task":"T-01","class":"research","lane":"local","model":"gemma4-cascade","trial":1,"dispatched":true,"outcome_class":"ok","verifier_pass":true}
{"task":"T-02","class":"research","lane":"local","model":"gemma4-cascade","trial":1,"dispatched":true,"outcome_class":"ok","verifier_pass":true}
`

// The 476-cell incident shape: a real effort pin against pre-effort rows must
// REFUSE before anything can dispatch.
func TestIntegrationEffortDriftRefuses(t *testing.T) {
	dir, goldset, oracle := intFixture(t, legacyLocalRows)
	code, _, se := intRun(t, dir,
		"-goldset", goldset, "-out", oracle, "-lanes", "local",
		"-local-model", "gemma4-cascade", "-local-effort", "high",
		"-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (refusal)\nstderr: %s", code, se)
	}
	if !strings.Contains(se, "EFFORT DRIFT") || !strings.Contains(se, "RE-SPENDS") {
		t.Fatalf("refusal must name the drift: %s", se)
	}
	b, _ := os.ReadFile(oracle)
	if string(b) != legacyLocalRows {
		t.Fatal("a refused run must not touch the oracle")
	}
}

// A typo'd model pin re-keys every recorded cell at once; v0.31.0's aggregate
// guard refused it and the round-3 rewrite silently dropped that protection
// (round-4 MAJOR). The model tier must refuse it again.
func TestIntegrationModelDriftRefuses(t *testing.T) {
	rows := `{"task":"T-01","class":"research","lane":"claude","model":"claude-sonnet-5","trial":1,"dispatched":true,"outcome_class":"ok","verifier_pass":true}
`
	dir, goldset, oracle := intFixture(t, rows)
	code, _, se := intRun(t, dir,
		"-goldset", goldset, "-out", oracle, "-tasks", "T-01", "-lanes", "claude",
		"-claude-model", "claude-sonnet-55", "-claude-effort", "unrecorded",
		"-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (model-drift refusal)\nstderr: %s", code, se)
	}
	if !strings.Contains(se, "MODEL DRIFT") || !strings.Contains(se, "claude-sonnet-5") {
		t.Fatalf("refusal must name the recorded model: %s", se)
	}
}

// -plan-only is a READ-ONLY preflight: it must show the drift a live run
// would refuse on, and it must not create the output oracle.
func TestIntegrationPlanOnlyIsReadOnlyAndShowsDrift(t *testing.T) {
	dir, goldset, oracle := intFixture(t, legacyLocalRows)
	code, so, _ := intRun(t, dir,
		"-goldset", goldset, "-out", oracle, "-lanes", "local",
		"-local-model", "gemma4-cascade", "-local-effort", "high", "-plan-only",
		"-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 0 {
		t.Fatalf("plan-only must exit 0, got %d", code)
	}
	if !strings.Contains(so, "EFFORT DRIFT") || !strings.Contains(so, "would REFUSE") {
		t.Fatalf("plan-only must show what a live run refuses on: %s", so)
	}

	fresh := filepath.Join(dir, "fresh.jsonl")
	code, _, _ = intRun(t, dir,
		"-goldset", goldset, "-out", fresh, "-lanes", "local",
		"-local-model", "gemma4-cascade", "-local-effort", "unrecorded", "-plan-only",
		"-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 0 {
		t.Fatalf("plan-only exit = %d", code)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Fatal("plan-only created the output oracle — the preflight is not read-only")
	}
}

// New cells pass the guard freely: a lane the oracle has never seen proceeds
// to dispatch (and here spawn-errors on the fake orchestrator, proving the
// guard did not fire) — the round-3 over-fire, kept fixed.
func TestIntegrationNewLanePassesGuard(t *testing.T) {
	dir, goldset, oracle := intFixture(t, legacyLocalRows)
	code, so, se := intRun(t, dir,
		"-goldset", goldset, "-out", oracle, "-lanes", "glm",
		"-glm-model", "glm-5.2", "-glm-effort", "unrecorded",
		"-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 0 {
		t.Fatalf("a new lane must pass the guard, got exit %d\nstderr: %s", code, se)
	}
	if !strings.Contains(so, "outcome=error") {
		t.Fatalf("the run must have reached dispatch (spawn errors on the fake binary): %s", so)
	}
	b, _ := os.ReadFile(oracle)
	if !strings.Contains(string(b), `"lane":"glm"`) {
		t.Fatal("dispatch-attempt rows must have been recorded")
	}
}

// -re-measure is the deliberate override: the same drifted run proceeds.
func TestIntegrationReMeasureOverridesDrift(t *testing.T) {
	dir, goldset, oracle := intFixture(t, legacyLocalRows)
	code, _, se := intRun(t, dir,
		"-goldset", goldset, "-out", oracle, "-lanes", "local",
		"-local-model", "gemma4-cascade", "-local-effort", "high",
		"-re-measure", "-orchestrate", filepath.Join(dir, "no-such-orchestrate.exe"))
	if code != 0 {
		t.Fatalf("-re-measure must override the drift refusal, got exit %d\nstderr: %s", code, se)
	}
	if !strings.Contains(se, "WARNING: -re-measure") {
		t.Fatalf("the override must be loud: %s", se)
	}
}

// The copilot served-model note must survive replayOne's return: the
// annotation runs in a defer, which only reaches the returned value through a
// NAMED result. The first live smoke (EX-01) lost the note to an unnamed one.
func TestReplayOneCopilotRowCarriesServedModel(t *testing.T) {
	_, goldset, _ := intFixture(t, "")
	tasks, err := goldtask.Load(goldset)
	if err != nil || len(tasks) == 0 {
		t.Fatalf("goldset: %v", err)
	}
	cfg := policyeval.Config{Lane: "copilot", Model: "auto", Effort: policyeval.EffortUnrecorded}
	stream := `{"type":"session.start","data":{"sessionId":"s"}}` + "\n" +
		`{"type":"assistant.message","data":{"content":"answer x","model":"gpt-5.6-luna"}}` + "\n" +
		`{"type":"result","data":{"message":"done"}}` + "\n"
	t.Setenv("GOLDREPLAY_FAKE_ORCH_STDOUT", stream)
	t.Setenv("GOLDREPLAY_FAKE_ORCH_EXIT", "0")
	row := replayOne(tasks[0], cfg, 1, os.Args[0], "", "", 30, 10, "", "")
	if row.OutcomeClass != "ok" || !row.Dispatched {
		t.Fatalf("fake dispatch must read as ok: %+v", row)
	}
	if !strings.Contains(row.Note, "served=gpt-5.6-luna") {
		t.Fatalf("served model lost on the return path: %+v", row)
	}
	if !row.VerifierPass {
		t.Fatalf("pure check over the fake stream (pattern x) must pass: %+v", row)
	}
	// dispatched-not-ok keeps the attribution too.
	t.Setenv("GOLDREPLAY_FAKE_ORCH_EXIT", "5")
	row = replayOne(tasks[0], cfg, 1, os.Args[0], "", "", 30, 10, "", "")
	if row.OutcomeClass != "dispatched-not-ok" || !strings.Contains(row.Note, "served=gpt-5.6-luna") {
		t.Fatalf("not-ok path lost the served model: %+v", row)
	}
	// a non-copilot lane never gets the tag.
	row = replayOne(tasks[0], policyeval.Config{Lane: "codex", Model: "gpt-5.6-terra", Effort: "high"}, 1, os.Args[0], "", "", 30, 10, "", "")
	if strings.Contains(row.Note, "served=") {
		t.Fatalf("codex row must not carry a served tag: %+v", row)
	}
}
