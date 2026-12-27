package ctxwindow

import (
	"errors"
	"strconv"
	"strings"
)

// ManualValues are the user's context_window.<model> pins.
func ManualValues(fields map[string]string) map[string]int64 {
	const prefix = "context_window."
	out := map[string]int64{}
	for k, v := range fields {
		if !strings.HasPrefix(k, prefix) || !ValidModel(k[len(prefix):]) {
			continue
		}
		if n, ok := Positive(v); ok {
			out[k[len(prefix):]] = n
		}
	}
	return out
}

// ProfileWindows is the profile's discovered and manual windows, manual winning.
func ProfileWindows(profile string) (map[string]int64, error) {
	path, err := ProfilePath(profile)
	if err != nil {
		return nil, err
	}
	return LoadInputs(path).Windows(), nil
}

// SetContext pins model's window, or clears the pin with "auto".
func SetContext(profile, model, value string) error {
	if !ValidModel(model) {
		return errors.New("context model id is invalid")
	}
	parsed, ok := ParseTokens(value)
	if value != "auto" && !ok {
		return errors.New("context tokens must be a positive integer of at most 10 digits, with an optional k or m suffix (for example 100000, 100k or 2m), or auto")
	}
	return profileLock(profile, func() error {
		path, err := ProfilePath(profile)
		if err != nil {
			return err
		}
		snap, err := snapshotOf(path)
		if err != nil {
			return err
		}
		switch snap.Fields["type"] {
		case "apikey", "proxy", "provider":
		default:
			return errors.New("context overrides apply to routed profiles")
		}
		f := Field{Key: "context_window." + model}
		if ok {
			f.Value = str(strconv.FormatInt(parsed, 10))
		}
		replaced, err := replaceFields(path, snap.Text, []Field{f}, snap.ID)
		if err == nil && !replaced {
			err = errors.New("profile changed while setting context; retry")
		}
		return err
	})
}
