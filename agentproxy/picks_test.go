package agentproxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func firstRequest(prompt string) []byte {
	return []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>context</system-reminder>"},{"type":"text","text":` + quote(prompt) + `}]}]}`)
}

// test_the_pending_key_is_the_routers: router/edge.go promptKey pins the same vector.
func TestThePendingKeyIsTheRouters(t *testing.T) {
	if got := PromptKey("  say hi\n"); got != "53eae7058490affdf5ca03d9cc9f08b34b7f408f21f6f8a5e397068709243ede" {
		t.Fatal(got)
	}
}

// test_a_pick_binds_the_one_agent_whose_prompt_it_names
func TestAPickBindsTheOneAgentWhoseSessionAndPromptItNames(t *testing.T) {
	agents := t.TempDir()
	if err := LeavePick(agents, "s1", "Fix parse()", Pick{Word: "kathy", Model: "claude-sonnet-5-5"}); err != nil {
		t.Fatal(err)
	}
	if !HasPending(agents, "s1") {
		t.Fatal("no pick waits")
	}
	if p, ok := Claim(agents, "s1", "a1", firstRequest("other work"), time.Now()); ok {
		t.Fatalf("an unrelated prompt bound %+v", p)
	}
	if p, ok := Claim(agents, "s1", "a1", firstRequest("Fix parse()\n"), time.Now()); !ok || p != (Pick{Word: "kathy", Model: "claude-sonnet-5-5"}) {
		t.Fatalf("%+v %v", p, ok)
	}
	if HasPending(agents, "s1") {
		t.Fatal("a claimed pick still waits")
	}
	if p, ok := Bound(agents, "a1"); !ok || p.Word != "kathy" {
		t.Fatalf("%+v %v", p, ok)
	}
	// Same-session fan-out, identical prompt: the pick went to the first agent;
	// the second finds none and falls through to the session's own route (#959).
	if p, ok := Claim(agents, "s1", "a2", firstRequest("Fix parse()"), time.Now()); ok {
		t.Fatalf("a second agent bound %+v", p)
	}
	for _, bad := range []string{"../a1", "a/1", "", "-a"} {
		if _, ok := Bound(agents, bad); ok {
			t.Errorf("%q named a binding", bad)
		}
	}
}

// test_a_foreign_stale_pick_never_binds_a_later_agent (#959 probe arm 2)
func TestAForeignClaimTakesNothing(t *testing.T) {
	agents := t.TempDir()
	LeavePick(agents, "s1", "Review the diff before merge", Pick{Word: "gw9", Model: "m9"})
	if !HasPending(agents, "s1") || HasPending(agents, "s2") {
		t.Fatal("the pick waits for the wrong session")
	}
	if _, ok := Claim(agents, "s2", "agentB", firstRequest("Review the diff before merge"), time.Now()); ok {
		t.Fatal("a foreign session's agent bound the pick")
	}
	if !HasPending(agents, "s1") { // the foreign claim took nothing
		t.Fatal("the pick was taken")
	}
	if p, ok := Claim(agents, "s1", "agentA", firstRequest("Review the diff before merge"), time.Now()); !ok || p.Word != "gw9" {
		t.Fatalf("%+v %v", p, ok)
	}
}

// test_a_claim_without_a_named_session_binds_nothing
func TestAClaimWithoutANamedSessionBindsNothing(t *testing.T) {
	for _, session := range []string{"", "../s1", "a/b", " s1"} {
		agents := t.TempDir()
		LeavePick(agents, "s1", "Fix parse()", Pick{Word: "kathy", Model: "m"})
		if HasPending(agents, session) {
			t.Errorf("%q: a request that names no session was parked", session)
		}
		if _, ok := Claim(agents, session, "a1", firstRequest("Fix parse()"), time.Now()); ok {
			t.Errorf("%q: bound a pick", session)
		}
		if !HasPending(agents, "s1") {
			t.Errorf("%q: the pick was taken", session)
		}
	}
}

// test_a_pick_nobody_claims_is_swept
func TestAPickNobodyClaimsIsSwept(t *testing.T) {
	agents := t.TempDir()
	LeavePick(agents, "s1", "late", Pick{Word: "kathy", Model: "m"})
	old := time.Now().Add(-pendingTTL - 5*time.Second)
	files, _ := filepath.Glob(filepath.Join(agents, "pending", "s1", "*.json"))
	for _, f := range files {
		os.Chtimes(f, old, old)
	}
	// Same session, expired: only the sweep keeps this matching pick from binding.
	if _, ok := Claim(agents, "s1", "a1", firstRequest("late"), time.Now()); ok {
		t.Fatal("an expired pick bound")
	}
	if HasPending(agents, "s1") {
		t.Fatal("the expired pick was not swept")
	}
}

func TestSweepReclaimsStaleTempArtifactsAndEmptySessionDirs(t *testing.T) {
	agents := t.TempDir()
	now := time.Now()
	stalePending := now.Add(-pendingTTL - 5*time.Second)
	staleBound := now.Add(-boundTTL - 5*time.Second)

	staleSessionDir := filepath.Join(agents, "pending", "s-stale")
	liveSessionDir := filepath.Join(agents, "pending", "s-live")
	for _, dir := range []string{staleSessionDir, liveSessionDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeWithTime := func(path string, mt time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	staleSessionTmp := filepath.Join(staleSessionDir, ".pick.orphan.tmp")
	staleFlatPendingTmp := filepath.Join(agents, "pending", ".pick.flat.tmp")
	staleBoundTmp := filepath.Join(agents, ".bound.orphan.tmp")
	staleClaimTmp := filepath.Join(agents, ".claim-a1-0123456789abcdef.tmp")
	freshSessionTmp := filepath.Join(liveSessionDir, ".pick.inflight.tmp")
	freshBoundJSON := filepath.Join(agents, "a-live.json")

	writeWithTime(staleSessionTmp, stalePending)
	writeWithTime(staleFlatPendingTmp, stalePending)
	writeWithTime(staleBoundTmp, staleBound)
	writeWithTime(staleClaimTmp, staleBound)
	writeWithTime(freshSessionTmp, now)
	writeWithTime(freshBoundJSON, now)

	Claim(agents, "s-live", "a1", firstRequest("unmatched"), now)

	for _, gone := range []string{staleSessionTmp, staleSessionDir, staleFlatPendingTmp, staleBoundTmp, staleClaimTmp} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s to be swept, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{liveSessionDir, freshSessionTmp, freshBoundJSON} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("expected %s to survive sweep, stat err=%v", kept, err)
		}
	}
}

func forkRequest(lastContent string) []byte {
	return []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"parent turn 1"},{"role":"assistant","content":"parent reply"},{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":` + quote(lastContent) + `}]}]}`)
}

func TestClaimForkSubagentLastMessageAndStrictFlag(t *testing.T) {
	t.Run("exact last message text block", func(t *testing.T) {
		agents := t.TempDir()
		staged := Pick{Word: "llmgate", Model: "gemini-4-carbon", Strict: true}
		want := Pick{Word: "llmgate", Model: "gemini-4-carbon", Strict: true, ForkPrefix: 3}
		if err := LeavePick(agents, "s1", "Review auth.go carefully", staged); err != nil {
			t.Fatal(err)
		}
		got, ok := Claim(agents, "s1", "fork-1", forkRequest("Review auth.go carefully\n"), time.Now())
		if !ok || got != want {
			t.Fatalf("got %+v ok=%v, want %+v", got, ok, want)
		}
		if b, ok := Bound(agents, "fork-1"); !ok || b != want {
			t.Fatalf("bound=%+v ok=%v, want %+v", b, ok, want)
		}
	})

	t.Run("boilerplate-wrapped fork directive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prompt string
			body   string
		}{
			{"suffix after blank line", "Review auth.go carefully", "STOP. READ THIS FIRST.\nYou are a forked subagent.\n\nReview auth.go carefully"},
			{"Directive prefix with epilogue", "Review auth.go carefully", "STOP. READ THIS FIRST.\nDirective: Review auth.go carefully\nReturn concise findings."},
			{"indented prompt with epilogue", "  1. Check auth.go", "STOP. READ THIS FIRST.\nDirective:   1. Check auth.go\nReturn concise findings."},
			{"line-start with epilogue", "Review auth.go carefully", "<fork>\nReview auth.go carefully\n</fork>"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agents := t.TempDir()
				staged := Pick{Word: "route", Model: "claude-opus-5-5", Strict: true}
				want := Pick{Word: "route", Model: "claude-opus-5-5", Strict: true, ForkPrefix: 3}
				if err := LeavePick(agents, "s1", tc.prompt, staged); err != nil {
					t.Fatal(err)
				}
				if _, ok := Claim(agents, "s1", "other", forkRequest("STOP. READ THIS FIRST.\nDirective: unrelated task\n"), time.Now()); ok {
					t.Fatal("unrelated wrapped message claimed the pick")
				}
				got, ok := Claim(agents, "s1", "fork-2", forkRequest(tc.body), time.Now())
				if !ok || got != want {
					t.Fatalf("got %+v ok=%v, want %+v", got, ok, want)
				}
			})
		}
	})

	t.Run("unpinned fork does not steal pending pick via Messages[0]", func(t *testing.T) {
		agents := t.TempDir()
		if err := LeavePick(agents, "s1", "parent turn 1", Pick{Word: "llmgate", Model: "gemini-4-carbon", Strict: true}); err != nil {
			t.Fatal(err)
		}
		if got, ok := Claim(agents, "s1", "unpinned-fork", forkRequest("Check tests"), time.Now()); ok {
			t.Fatalf("unpinned fork stole fresh subagent pick via Messages[0]: %+v", got)
		}
		// Fresh single-message subagent still claims it cleanly.
		got, ok := Claim(agents, "s1", "fresh-1", []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"parent turn 1"}]}`), time.Now())
		if !ok || got.Word != "llmgate" || got.ForkPrefix != 0 {
			t.Fatalf("fresh subagent failed to claim pick: %+v ok=%v", got, ok)
		}
	})

	t.Run("LeaveMarkedPick isolates parallel forks and auto-router picks", func(t *testing.T) {
		agents := t.TempDir()
		id1, id2 := NewPinMarker(), NewPinMarker()
		if err := LeaveMarkedPick(agents, "s1", id1, Pick{Word: "kathy", Model: "claude-fable-5-2", Strict: true}); err != nil {
			t.Fatal(err)
		}
		if err := LeaveMarkedPick(agents, "s1", id2, Pick{Word: "llmgate", Model: "gemini-4-carbon", Strict: true}); err != nil {
			t.Fatal(err)
		}
		// Duplicate marker ID is rejected atomically.
		if err := LeaveMarkedPick(agents, "s1", id1, Pick{Word: "other", Strict: true}); !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist on duplicate marker ID, got %v", err)
		}
		// Auto-router pick for the same bare prompt does NOT overwrite either strict marked pick.
		if err := LeavePick(agents, "s1", "Review diff", Pick{Word: "ds", Model: "deepseek-reasoner"}); err != nil {
			t.Fatal(err)
		}
		// Second fork arrives first with wrapped boilerplate: claims id2 cleanly.
		got2, ok2 := Claim(agents, "s1", "fork-2", forkRequest("STOP.\nDirective: "+AppendPinMarker("Review diff", id2)+"\nBe brief."), time.Now())
		if !ok2 || got2 != (Pick{Word: "llmgate", Model: "gemini-4-carbon", Strict: true, ForkPrefix: 3}) {
			t.Fatalf("fork-2 got %+v ok=%v", got2, ok2)
		}
		got1, ok1 := Claim(agents, "s1", "fork-1", forkRequest("STOP.\nDirective: "+AppendPinMarker("Review diff", id1)+"\nBe brief."), time.Now())
		if !ok1 || got1 != (Pick{Word: "kathy", Model: "claude-fable-5-2", Strict: true, ForkPrefix: 3}) {
			t.Fatalf("fork-1 got %+v ok=%v", got1, ok1)
		}
		// Unmarked missing marker returns false (never falls back to auto-router pick) and FindPinMarker detects it.
		missingBody := forkRequest(AppendPinMarker("Review diff", NewPinMarker()))
		if _, ok := Claim(agents, "s1", "fork-missing", missingBody, time.Now()); ok {
			t.Fatal("missing marker must not fall through to prompt-hash pick")
		}
		if _, has := FindPinMarker(missingBody); !has {
			t.Fatal("FindPinMarker should detect strict marker in fork body")
		}
		// Resumed multi-message fresh subagent: marker sits in Messages[0], not Messages[len-1].
		resumedBody, err := json.Marshal(map[string]any{
			"model": "claude-opus-5-5",
			"messages": []map[string]any{
				{"role": "user", "content": AppendPinMarker("Initial task", id1)},
				{"role": "assistant", "content": "ok"},
				{"role": "user", "content": "follow-up"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if gotID, has := FindPinMarker(resumedBody); !has || gotID != id1 {
			t.Fatalf("FindPinMarker should detect strict marker in Messages[0] of resumed subagent, got id=%q has=%v", gotID, has)
		}
	})
}
