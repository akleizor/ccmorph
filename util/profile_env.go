package util

import (
	"github.com/akleizor/ccmorph/profile"
)

// ProfileEnv reads, validates and builds the profile's launch environment, one
// VAR=value per entry, with its type. A refusal is the error; removed-key notices
// go to notice.
func ProfileEnv(state, profiles, name string, notice func(string)) (typ string, env []string, err error) {
	f, err := profile.Read(state, name, true, profile.Defaults(), notice)
	if err == nil {
		err = profile.Validate(name, f)
	}
	if err == nil {
		env, err = profile.Env(name, profiles, f)
	}
	if err != nil {
		return "", nil, err
	}
	return f["type"], env, nil
}
