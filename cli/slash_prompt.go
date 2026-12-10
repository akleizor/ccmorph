package cli

// _slash_prompt answers Claude Code's UserPromptSubmit hook for the plugin's
// two informational slash commands (#1118). `/ccmorph:profile` and a bare
// `/ccmorph:hop` state a local fact — which profile this session runs on, and
// which others it could move to — but as prompt-type skills they handed that
// fact to the model, which guessed at it on a billed turn. The hook blocks
// those two invocations before the skill expands and shows the CLI's own
// answer as the block reason. Everything else — a named hop, prose that
// merely mentions the command, a malformed payload or trailing non-whitespace
// input — prints nothing and exits 0, so the prompt takes its original path.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	slashProfileCommand = "/ccmorph:profile"
	slashHopCommand     = "/ccmorph:hop"
)

// skipJSONWhitespace streams past JSON's four whitespace bytes, leaving the
// first other byte unread. In particular, surrounding padding does not have
// to fit in memory or count toward the size of the object.
func skipJSONWhitespace(r *bufio.Reader) error {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return err
		}
		switch b {
		case ' ', '\t', '\n', '\r':
		default:
			return r.UnreadByte()
		}
	}
}

// slashPrompt is `ccmorph-core cli _slash_prompt`: a hidden verb, like hop's
// --slash flag — never in help, usage or a public manifest. The hook session
// id from the payload feeds hop's session guard; the relay guard reads
// CCMORPH_RELAY_ID from the inherited environment, exactly as the shell that
// expands `! ccmorph hop` sees it. The answer is the same string the CLI
// prints, chosen without destination validation, picking, route probing,
// signalling or writing anything a switch would.
func (l *launcher) slashPrompt() int {
	var input struct {
		HookEventName string `json:"hook_event_name"`
		Prompt        string `json:"prompt"`
		SessionID     string `json:"session_id"`
	}
	in := bufio.NewReader(os.Stdin)
	if skipJSONWhitespace(in) != nil {
		return 0
	}
	if b, err := in.Peek(1); err != nil || b[0] != '{' {
		return 0
	}
	dec := json.NewDecoder(in)
	var raw json.RawMessage
	// Validate the original bytes: encoding/json otherwise silently replaces
	// invalid UTF-8 in strings, including fields the hook does not read.
	if dec.Decode(&raw) != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &input) != nil {
		return 0
	}
	// Include any bytes the decoder read ahead before checking for real EOF.
	tail := bufio.NewReader(io.MultiReader(dec.Buffered(), in))
	if skipJSONWhitespace(tail) != io.EOF {
		return 0
	}
	if input.HookEventName != "UserPromptSubmit" {
		return 0
	}
	var answer string
	switch strings.TrimSpace(input.Prompt) {
	case slashProfileCommand:
		answer = l.localProfileAnswer()
	case slashHopCommand:
		answer = l.localHopAnswer(input.SessionID)
	default:
		return 0
	}
	out, err := json.Marshal(map[string]string{"decision": "block", "reason": answer})
	if err != nil {
		// Never fail the hook on an encoding fault: silence sends the prompt
		// back on its old path, which is the pre-hook behaviour, not a loss.
		return 0
	}
	fmt.Fprintln(os.Stdout, string(out))
	return 0
}

// localProfileAnswer is `ccmorph profile`'s one answer in hook words: the
// running profile's name, or the same refusal the verb gives with no name.
func (l *launcher) localProfileAnswer() string {
	if name := l.sessionProfile(); name != "" {
		return name
	}
	return "not inside a ccmorph session"
}

// localHopAnswer is a bare `ccmorph hop`'s answer in hook words: the profiles
// worth hopping to, this session's marked. The guards and the refusals are
// hop's own words — a hook with no session id and a session the relay never
// launched both hear exactly what the terminal hears, and nothing here ever
// falls through into a prompt instead.
func (l *launcher) localHopAnswer(session string) string {
	if session == "" {
		// The terminal's own words for a bare hop with no session (#1332), so
		// the hook and the verb cannot tell one user two stories (#1118).
		return "not inside a ccmorph session"
	}
	relay := os.Getenv("CCMORPH_RELAY_ID")
	if !relayValid(relay) {
		return "this session was not launched by the ccmorph relay"
	}
	current, _ := l.sessionCurrent(relay)
	return l.hopChoicesText(current)
}
