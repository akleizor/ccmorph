// Package agyadapter configures acpbridge for the official Antigravity CLI
// (`agy acp --stdio`), keeping auth isolation, effort-variant synthesis,
// system-prompt append metadata, and AGY_ERROR classification in one small driver.
package agyadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/akleizor/ccmorph/acpbridge"
	"github.com/akleizor/ccmorph/util/agymodel"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/wire"
)

type agyErrorClass struct {
	status int
	kind   string
}

var agyShortErrorClasses = map[string]agyErrorClass{
	"RESOURCE_EXHAUSTED": {http.StatusTooManyRequests, "rate_limit_error"},
	"UNAUTHENTICATED":    {http.StatusUnauthorized, "authentication_error"},
	"PERMISSION_DENIED":  {http.StatusForbidden, "permission_error"},
	"NOT_FOUND":          {http.StatusNotFound, "not_found_error"},
	"INVALID_ARGUMENT":   {http.StatusBadRequest, "invalid_request_error"},
	"UNAVAILABLE":        {529, "overloaded_error"},
}

// Backend returns the acpbridge.Backend descriptor for Antigravity CLI.
func Backend() acpbridge.Backend {
	return acpbridge.Backend{
		Name:               "agy",
		DisplayName:        "Antigravity",
		ThoughtSignature:   wire.AgyThoughtSignature,
		DefaultBinary:      "agy",
		BinaryFlag:         "agy",
		LegacyKeyEnv:       "CCMORPH_AGY_KEY",
		SystemPromptEnv:    []string{"AGY_SYSTEM_PROMPT", "CCMORPH_AGY_SYSTEM_PROMPT"},
		PrepareCommand:     prepareAgyCommand,
		ListModels:         listAgyModels,
		CanSysAppend:       agyCanSysAppend,
		SessionNewMeta:     agySessionNewMeta,
		IsEffort:           agymodel.IsAgyEffort,
		FallbackEffortBase: agymodel.StripAgyEffortSuffix,
		SanitizeSystemText: bridge.SanitizeAntigravityText,
		ClassifyError:      classifyAgyStructuredError,
	}
}

// NewServer constructs an Antigravity-backed acpbridge.Server for callers and tests.
func NewServer(agy string) *acpbridge.Server {
	return &acpbridge.Server{Backend: Backend(), Binary: agy}
}

// Serve runs `ccmorph-driver-agy serve --port N --tmp <dir> [--agy path] [--bridge-state path]`.
func Serve(args []string, version string) int {
	s := NewServer("")
	s.Version = version
	return s.Serve(args)
}

func prepareAgyCommand(binary, _ string) (*exec.Cmd, error) {
	geminiDir, err := prepareStrictACPDir()
	if err != nil {
		return nil, fmt.Errorf("prepare agy acp settings: %w", err)
	}
	cmd := exec.Command(binary, "acp", "--stdio", "--gemini-dir", geminiDir, "--cli_dir_name", acpStrictCLIDirName, "--include-default-customizations=false")
	cmd.Env = agymodel.AgyChildEnv(os.Environ())
	return cmd, nil
}

func listAgyModels(ctx context.Context, binary string) (acpbridge.Catalog, error) {
	syncExistingStrictAuthSymlinks()
	list, err := agymodel.AgyModels(ctx, binary)
	if err != nil {
		return acpbridge.Catalog{}, err
	}
	rows := make([]acpbridge.Model, 0, len(list))
	known := make(map[string]bool, len(list))
	variants := make(map[string]string)
	counts := agymodel.AgyEffortBaseCounts(list)
	for _, m := range list {
		known[m.ID] = true
		rows = append(rows, acpbridge.NewModel(m.ID, m.Name))
	}
	for _, m := range list {
		if base, ok := agymodel.AgyEffortVariantBase(m, counts); ok {
			variants[m.ID] = base
			if !known[base] {
				known[base] = true
				rows = append(rows, acpbridge.NewModel(base, agymodel.StripAgyEffortLabel(m.Name)))
			}
		}
	}
	return acpbridge.Catalog{Models: rows, EffortVariants: variants}, nil
}

func agyCanSysAppend(initRaw json.RawMessage) bool {
	var initRes struct {
		AgentCapabilities struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append bool `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	return json.Unmarshal(initRaw, &initRes) == nil && initRes.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
}

func agySessionNewMeta(sysAppend string, canSysAppend bool) map[string]any {
	meta := map[string]any{"disableBuiltInTools": true}
	if canSysAppend && sysAppend != "" {
		meta["antigravity"] = map[string]any{"systemPrompt": map[string]any{"append": sysAppend}}
	}
	return meta
}

func classifyAgyStructuredError(err error) (int, string, bool) {
	if err == nil {
		return 0, "", false
	}
	_, raw, ok := strings.Cut(err.Error(), "AGY_ERROR:")
	if !ok {
		return 0, "", false
	}
	var ae struct {
		ShortError string `json:"short_error"`
	}
	if json.NewDecoder(strings.NewReader(strings.TrimSpace(raw))).Decode(&ae) != nil {
		return 0, "", false
	}
	c, ok := agyShortErrorClasses[strings.ToUpper(ae.ShortError)]
	return c.status, c.kind, ok
}
