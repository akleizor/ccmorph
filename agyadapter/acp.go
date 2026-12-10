package agyadapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"time"
)

// mediaAttachment is an inline base64 image or binary document (e.g. PDF)
// extracted from an Anthropic /v1/messages request (including nested inside
// tool_result blocks from Claude Code's Read tool). When a turn carries any
// mediaAttachment, the adapter routes that turn through `agy acp --stdio`
// instead of `agy -p --input-format stream-json`, because ACP natively accepts
// inline ImageContentBlock and EmbeddedResourceContentBlock payloads.
type mediaAttachment struct {
	kind      string // "image" or "resource"
	mediaType string
	payload   string // base64-encoded bytes
}

// effortACPSpellings maps each effort value resolveEffort can return — "none"
// plus profile.Efforts, the repo's one effort table — to the value sent as the
// ACP session's thought_level. agy itself decides which values a given model
// offers; a value it refuses comes back in agy's own words and ends the turn,
// so a requested effort is never replaced by the session default without the
// user hearing about it. TestEffortTableCoversEveryResolvedLevel names any
// value missing here, so a seventh spelling cannot be added to the shared
// table for one path and dropped on the other.
var effortACPSpellings = map[string]string{
	"none":   "none",
	"low":    "low",
	"medium": "medium",
	"high":   "high",
	"xhigh":  "xhigh",
	"max":    "max",
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpUpdateParams struct {
	Update struct {
		SessionUpdate string `json:"sessionUpdate"`
		Content       struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"update"`
}

type acpPromptResult struct {
	Usage struct {
		InputTokens      int `json:"inputTokens"`
		OutputTokens     int `json:"outputTokens"`
		CachedReadTokens int `json:"cachedReadTokens"`
		ThoughtTokens    int `json:"thoughtTokens"`
	} `json:"usage"`
}

func extForMIME(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "application/pdf":
		return ".pdf"
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	default:
		return ".bin"
	}
}

func acpPromptBlocks(prompt string, media []mediaAttachment) []map[string]any {
	blocks := make([]map[string]any, 0, 1+len(media))
	if prompt != "" {
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": prompt,
		})
	}
	for i, m := range media {
		switch m.kind {
		case "image":
			blocks = append(blocks, map[string]any{
				"type":     "image",
				"mimeType": m.mediaType,
				"data":     m.payload,
			})
		case "resource":
			blocks = append(blocks, map[string]any{
				"type": "resource",
				"resource": map[string]any{
					"uri":      fmt.Sprintf("file:///attachment-%d%s", i+1, extForMIME(m.mediaType)),
					"mimeType": m.mediaType,
					"blob":     m.payload,
				},
			})
		}
	}
	return blocks
}

// errACPClosedBeforeAnswer marks a stream that ended before the request's
// response arrived. The deferred cleanup replaces it with agy's stderr words
// once cmd.Wait() has returned, never while os/exec still owns that buffer.
var errACPClosedBeforeAnswer = errors.New("agy acp closed before answering")

// runAgyACP executes one multimodal turn through `agy acp --stdio` so base64
// images and binary documents (such as PDFs) reach the model natively instead
// of being dropped as text placeholders. Any server-initiated tool permission
// request is cancelled immediately so agy cannot execute its own built-in tools
// behind the client harness.
func runAgyACP(ctx context.Context, agy string, opts agyOpts, prompt string, media []mediaAttachment, onDelta func(string)) (res Result, err error) {
	cmd, cancelAt := newAgyCmd(ctx, agy, []string{"acp", "--stdio"}, opts.workDir)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Result{}, fmt.Errorf("open agy acp stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("open agy acp stdout: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start agy acp: %w", err)
	}
	pgid := cmd.Process.Pid
	defer func() {
		_ = stdin.Close()
		// Close stdin first so acp exits cleanly on EOF; escalate the group if
		// it lingers or if the turn was cancelled.
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			if cancelAt.Load() == 0 {
				cancelAt.Store(time.Now().UnixNano())
				_ = syscall.Kill(-pgid, syscall.SIGTERM)
			}
			<-done
		}
		if cancelAt.Load() != 0 || ctx.Err() != nil {
			reapGroup(pgid, cancelAt.Load())
		}
		// Wait has returned, so os/exec's copier is done: agy's words can be
		// read without racing it. A stream that closed early is reported in
		// agy's own words, exactly as before, but only from here.
		if errors.Is(err, errACPClosedBeforeAnswer) {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				err = errors.New(msg)
			}
		}
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)

	newline := []byte{'\n'}
	send := func(obj any) error {
		raw, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		if _, err := stdin.Write(raw); err != nil {
			return err
		}
		_, err = stdin.Write(newline)
		return err
	}

	var respBuf strings.Builder
	roundTrip := func(id int, method string, params any, streamText bool) (json.RawMessage, error) {
		if err := send(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		}); err != nil {
			return nil, fmt.Errorf("write acp %s: %w", method, err)
		}
		wantID := fmt.Sprintf("%d", id)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			var msg acpMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			// Reject any server-initiated request (such as session/request_permission)
			// so agy never executes its own built-in tools behind Claude Code.
			if msg.Method != "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
				_ = send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"outcome": map[string]string{"outcome": "cancelled"},
					},
				})
				continue
			}
			if msg.Method == "session/update" && streamText {
				var up acpUpdateParams
				if json.Unmarshal(msg.Params, &up) == nil &&
					up.Update.SessionUpdate == "agent_message_chunk" &&
					up.Update.Content.Type == "text" &&
					up.Update.Content.Text != "" {
					respBuf.WriteString(up.Update.Content.Text)
					if onDelta != nil {
						onDelta(up.Update.Content.Text)
					}
				}
				continue
			}
			if strings.TrimSpace(string(msg.ID)) == wantID && (len(msg.Result) > 0 || msg.Error != nil) {
				if msg.Error != nil {
					return nil, errors.New(msg.Error.Message)
				}
				return msg.Result, nil
			}
		}
		if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read agy acp stream: %w", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Do not touch stderr here: os/exec is still copying into it until
		// Wait returns. The deferred cleanup reads it once the child is gone.
		return nil, fmt.Errorf("%w %s", errACPClosedBeforeAnswer, method)
	}

	if _, err := roundTrip(1, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, false); err != nil {
		return Result{}, err
	}

	cwd := opts.workDir
	if cwd == "" {
		cwd = "."
	}
	newResRaw, err := roundTrip(2, "session/new", map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
	}, false)
	if err != nil {
		return Result{}, err
	}
	var newRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(newResRaw, &newRes); err != nil || newRes.SessionID == "" {
		return Result{}, fmt.Errorf("agy acp session/new returned no sessionId")
	}

	reqID := 3
	if opts.model != "" {
		if _, err := roundTrip(reqID, "session/set_model", map[string]any{
			"sessionId": newRes.SessionID,
			"modelId":   opts.model,
		}, false); err != nil {
			return Result{}, err
		}
		reqID++
	}
	if opts.effort != "" {
		spelling, ok := effortACPSpellings[opts.effort]
		if !ok {
			// resolveEffort admits only util.IsAgyEffort values, so this
			// happens when a level was added to the shared effort table
			// without an ACP spelling. End the turn by naming it: a silent
			// session default would change the user's effort without telling
			// them.
			return Result{}, fmt.Errorf("agy acp cannot carry effort %q: no thought_level spelling; add it to effortACPSpellings", opts.effort)
		}
		if _, err := roundTrip(reqID, "session/set_config_option", map[string]any{
			"sessionId": newRes.SessionID,
			"configId":  "thought_level",
			"value":     spelling,
		}, false); err != nil {
			return Result{}, err
		}
		reqID++
	}
	if opts.jsonSchema != "" {
		note := "Return ONLY raw JSON matching this schema (no markdown fences): " + opts.jsonSchema
		if prompt != "" {
			prompt += "\n\n" + note
		} else {
			prompt = note
		}
	}

	promptResRaw, err := roundTrip(reqID, "session/prompt", map[string]any{
		"sessionId": newRes.SessionID,
		"prompt":    acpPromptBlocks(prompt, media),
	}, true)
	if err != nil {
		return Result{}, err
	}

	var pr acpPromptResult
	_ = json.Unmarshal(promptResRaw, &pr)
	res = Result{
		ConversationID: newRes.SessionID,
		Status:         "SUCCESS",
		Response:       respBuf.String(),
	}
	res.Usage.InputTokens = pr.Usage.InputTokens
	res.Usage.OutputTokens = pr.Usage.OutputTokens
	res.Usage.CacheReadTokens = pr.Usage.CachedReadTokens
	res.Usage.ThinkingTokens = pr.Usage.ThoughtTokens
	return res, nil
}
