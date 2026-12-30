package quirks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/shim"
)

var (
	effortLevels      = []string{"low", "medium", "high", "xhigh", "max"}
	outputConfigBytes = []byte(`"output_config"`)
	effortRegexOnce   sync.Once
	effortStrip       *regexp.Regexp
	effortError       *regexp.Regexp
	effortChoices     *regexp.Regexp
)

func initEffortRegex() {
	effortRegexOnce.Do(func() {
		// Tie validation language to the field, not to an unrelated error that
		// happens to echo part of the request.
		quote := `["'` + "`" + `]?`
		field := `\b(?:output_config\.effort|reasoning_effort|effort|output_config)\b` + quote
		list := `(?:one of|supported values|allowed values|input should be)`
		effortStrip = regexp.MustCompile(`(?i)(?:\b(?:(?:unknown|unrecognized|unsupported)\s+(?:request\s+)?(?:field|parameter|argument)(?:\s+supplied)?|does not support)\s*[:"' ` + "`" + `]*` + field + `(?:$|[\s,:;]|\.$)|` + field + `[:\s]+(?:is\s+)?(?:not supported|unsupported|unrecognized|unknown field|extra inputs are not permitted)\b)`)
		effortError = regexp.MustCompile(`(?i)(?:\b(?:invalid|unsupported|unknown)\s+(?:value for\s+)?` + quote + field + `(?:$|[\s,:;]|\.$)|` + field + `[:\s]+(?:(?:value\s+)?` + quote + `(?:` + strings.Join(effortLevels, "|") + `)` + quote + `\s+)?(?:is\s+)?(?:not\s+)?(?:invalid|unsupported|not supported|must be|expected|` + list + `)\b)`)
		effortChoices = regexp.MustCompile(`\b` + list + `(?:\s+(?:is|are))?\b[:\s\[({]*((?:` + quote + `(?:` + strings.Join(effortLevels, "|") + `)\b` + quote + `(?:\s*,\s*(?:(?:or|and)\s+)?|\s+(?:or|and)\s+|\s*)?)+)`)
	})
}

// effortCache is private to one set of shim hooks. Empty replacements omit effort.
type effortCache struct {
	mu      sync.RWMutex
	byModel map[string]map[string]string
}

type effortMatch struct {
	model, effort string
	top, members  []shim.Member
	oc, value     shim.Span
}

func readModelEffort(body []byte) (effortMatch, bool) {
	top, ok := shim.TopObject(body)
	if !ok {
		return effortMatch{}, false
	}
	m, hasModel := shim.FindMember(top, "model")
	oc, hasConfig := shim.FindMember(top, "output_config")
	if !hasModel || !hasConfig {
		return effortMatch{}, false
	}
	members := shim.ObjectAt(body, oc)
	v, found := shim.FindMember(members, "effort")
	if !found {
		return effortMatch{}, false
	}
	model, _ := shim.StringOf(body, m)
	effort, _ := shim.StringOf(body, v)
	if model == "" || !slices.Contains(effortLevels, effort) {
		return effortMatch{}, false
	}
	return effortMatch{model: model, effort: effort, top: top, members: members, oc: oc, value: v}, true
}

func rewriteEffort(body []byte, m effortMatch, next string) []byte {
	edit := shim.Edit{Start: m.value.Start, End: m.value.End, Raw: shim.Quote(next)}
	if next == "" {
		object, start, value := m.members, m.oc.Start, m.value
		if len(m.members) == 1 {
			object, start, value = m.top, bytes.IndexByte(body, '{'), m.oc
		}
		i := slices.IndexFunc(object, func(mb shim.Member) bool { return mb.Value == value })
		// A non-first member owns the preceding comma; the first owns the following one.
		edit = shim.Edit{Start: start + 1, End: value.End}
		if i > 0 {
			edit.Start = object[i-1].Value.End
		} else if len(object) > 1 {
			edit.End += bytes.IndexByte(body[value.End:], ',') + 1
		}
	}
	return shim.Apply(body, []shim.Edit{edit})
}

func (c *effortCache) repair(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, outputConfigBytes) {
		return nil, false
	}
	c.mu.RLock()
	empty := len(c.byModel) == 0
	c.mu.RUnlock()
	if empty {
		return nil, false
	}
	m, ok := readModelEffort(body)
	if !ok {
		return nil, false
	}
	c.mu.RLock()
	next, known := c.byModel[m.model][m.effort]
	c.mu.RUnlock()
	if known {
		return rewriteEffort(body, m, next), true
	}
	return nil, false
}

func (c *effortCache) resend(body, response []byte) []byte {
	initEffortRegex()
	var envelope struct {
		Message string
		Detail  string
		Param   string
		Error   struct {
			Message string
			Param   string
		}
	}
	text := string(response)
	if json.Unmarshal(response, &envelope) == nil {
		if joined := strings.TrimSpace(envelope.Error.Message + "\n" + envelope.Message + "\n" + envelope.Detail); joined != "" {
			text = joined
			if param := strings.TrimSpace(envelope.Error.Param); param != "" {
				text = param + ": " + text
			} else if param := strings.TrimSpace(envelope.Param); param != "" {
				text = param + ": " + text
			}
		}
	}
	strip := effortStrip.MatchString(text)
	if !strip && !effortError.MatchString(text) {
		return nil
	}
	m, ok := readModelEffort(body)
	if !ok {
		return nil
	}
	next, explicit := lowerEffort(strings.ToLower(text), m.effort, strip)
	c.mu.Lock()
	if c.byModel[m.model] == nil {
		c.byModel[m.model] = make(map[string]string)
	}
	learned := c.byModel[m.model]
	if explicit {
		delete(learned, next) // an explicit allowed value supersedes an old rejection
	} else if known, ok := learned[next]; ok {
		next = known
		if next == m.effort {
			next = ""
		}
	}
	for requested, target := range learned {
		if target == m.effort {
			learned[requested] = next // an earlier clamp can itself be rejected on a later turn
		}
	}
	learned[m.effort] = next
	c.mu.Unlock()
	action := "without effort"
	if next != "" {
		action = fmt.Sprintf("with %q", next)
	}
	fmt.Fprintf(os.Stderr, "shim: upstream rejected effort %q for %q; resending %s\n", m.effort, m.model, action)
	return rewriteEffort(body, m, next)
}

func lowerEffort(text, effort string, strip bool) (string, bool) {
	i := slices.Index(effortLevels, effort)
	if list := effortChoices.FindStringSubmatch(text); list != nil {
		allowed := strings.FieldsFunc(list[1], func(r rune) bool { return r < 'a' || r > 'z' })
		var higher string
		for j, level := range slices.Backward(effortLevels) {
			if !slices.Contains(allowed, level) {
				continue
			}
			if j < i {
				return level, true
			}
			if j > i {
				higher = level
			}
		}
		if higher != "" {
			return higher, true
		}
	}
	if strip || i == 0 {
		return "", strip
	}
	// Translators map Anthropic "max" to wire "xhigh"; if upstream rejects
	// "xhigh" without listing allowed values, stepping max->xhigh would resend
	// the same rejected wire value.
	if effort == "max" && strings.Contains(text, "xhigh") && !strings.Contains(text, "max") {
		return "high", false
	}
	return effortLevels[i-1], false
}
