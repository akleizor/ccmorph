package util

// SkipNotice is the one line a reader says for a profile whose conf it cannot
// read: the name it skipped and the repair that would load it again (GH-839).
// The cli listings, the router's notes and its hook's stderr each call this one,
// so the sentence cannot drift between the surfaces that name a refused conf
// (GH-1138). repair is the caller's: the cli spells it through its launcher
// (a stem with no private state of its own names the file, not a profile);
// elsewhere it is profile.Repair. The "ccmorph: " a cli listing puts before its
// lines belongs to the caller's surface, not to this sentence.
func SkipNotice(name, repair string) string {
	return "skipping invalid profile '" + name + "' — " + repair
}
