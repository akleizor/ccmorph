package util

import "os"

// SettingsValid reports whether every existing file named is a JSON object.
func SettingsValid(paths ...string) bool {
	for _, p := range paths {
		v, err := loadJSON(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if asObj(v) == nil {
			return false
		}
	}
	return true
}
