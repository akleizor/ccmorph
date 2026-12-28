// Package acpbridge serves the Anthropic Messages API over any stdio ACP
// (Agent Client Protocol) CLI, providing tool calling, incremental SSE
// streaming, multimodal attachments, effort mapping, and in-memory session
// continuation. Concrete CLI drivers supply a small Backend descriptor.
package acpbridge

import (
	"context"
	"encoding/json"
	"os/exec"
)

// Model describes one model row returned by /v1/models and /v1/models/{id}.
type Model struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	ContextWindow      int      `json:"context_window,omitempty"`
}

// NewModel builds a Messages-API model row with standard defaults.
func NewModel(id, displayName string) Model {
	return Model{
		ID:                 id,
		Object:             "model",
		DisplayName:        displayName,
		SupportedEndpoints: []string{"/v1/messages"},
	}
}

// Catalog is the model inventory discovered by a Backend.
type Catalog struct {
	Models         []Model
	EffortVariants map[string]string // optional fixed-effort model ID -> base model ID
}

// Result is one completed ACP turn normalized for Anthropic Messages output.
type Result struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	StopReason     string `json:"stop_reason,omitempty"`
	Thought        string `json:"thought,omitempty"`
	Response       string `json:"response"`
	Error          string `json:"error,omitempty"`
	ContextWindow  int    `json:"context_window,omitempty"`
	Usage          struct {
		InputTokens         int `json:"input_tokens"`
		OutputTokens        int `json:"output_tokens"`
		CacheReadTokens     int `json:"cache_read_tokens"`
		CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
		ThinkingTokens      int `json:"thinking_tokens"`
	} `json:"usage"`
}

// Backend configures acpbridge for a specific ACP-speaking CLI.
type Backend struct {
	Name             string   // short provider slug, e.g. "agy"
	DisplayName      string   // human label used in tool bridge reminders, e.g. "Antigravity"
	ThoughtSignature string   // signature emitted on thinking blocks (default "<Name>-thought")
	DefaultBinary    string   // default CLI executable name (default Name)
	BinaryFlag       string   // CLI flag for overriding executable (default "bin")
	LegacyKeyEnv     string   // optional legacy bridge key env var
	SystemPromptEnv  []string // env vars checked for "append" system-prompt opt-in

	// PrepareCommand returns the *exec.Cmd (path, args, env) for one ACP stdio
	// worker. acpbridge attaches Dir, Stdin, Stdout, Stderr, and Setpgid.
	// When nil, acpbridge runs `<binary> --acp`.
	PrepareCommand func(binary, workDir string) (*exec.Cmd, error)

	// ListModels discovers the backend's model catalog for /v1/models.
	ListModels func(ctx context.Context, binary string) (Catalog, error)

	// Optional provider-specific hooks; nil selects generic ACP defaults.
	CanSysAppend       func(initRaw json.RawMessage) bool
	SessionNewMeta     func(sysAppend string, canSysAppend bool) map[string]any
	IsEffort           func(effort string) bool
	FallbackEffortBase func(model string) (string, bool)
	SanitizeSystemText func(text string) string
	ClassifyError      func(err error) (status int, kind string, ok bool)
}

func (b Backend) name() string {
	if b.Name != "" {
		return b.Name
	}
	return "acp"
}

func (b Backend) displayName() string {
	if b.DisplayName != "" {
		return b.DisplayName
	}
	return "CLI"
}

func (b Backend) thoughtSignature() string {
	if b.ThoughtSignature != "" {
		return b.ThoughtSignature
	}
	return b.name() + "-thought"
}

func (b Backend) binaryFlag() string {
	if b.BinaryFlag != "" {
		return b.BinaryFlag
	}
	return "bin"
}

func (b Backend) defaultBinary() string {
	if b.DefaultBinary != "" {
		return b.DefaultBinary
	}
	return b.name()
}

func (b Backend) prepareCommand(binary, workDir string) (*exec.Cmd, error) {
	if b.PrepareCommand != nil {
		return b.PrepareCommand(binary, workDir)
	}
	return exec.Command(binary, "--acp"), nil
}

func (b Backend) canSysAppend(initRaw json.RawMessage) bool {
	if b.CanSysAppend != nil {
		return b.CanSysAppend(initRaw)
	}
	return false
}

func (b Backend) sessionNewMeta(sysAppend string, canSysAppend bool) map[string]any {
	if b.SessionNewMeta != nil {
		return b.SessionNewMeta(sysAppend, canSysAppend)
	}
	return map[string]any{"disableBuiltInTools": true}
}

func (b Backend) isEffort(effort string) bool {
	if b.IsEffort != nil {
		return b.IsEffort(effort)
	}
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

func (b Backend) fallbackEffortBase(model string) (string, bool) {
	if b.FallbackEffortBase != nil {
		return b.FallbackEffortBase(model)
	}
	return "", false
}

func (b Backend) sanitizeSystemText(text string) string {
	if b.SanitizeSystemText != nil {
		return b.SanitizeSystemText(text)
	}
	return text
}

func (b Backend) classifyError(err error) (int, string) {
	if b.ClassifyError != nil {
		if status, kind, ok := b.ClassifyError(err); ok {
			return status, kind
		}
	}
	return ClassifyError(err)
}
