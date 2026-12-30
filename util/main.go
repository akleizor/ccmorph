// Package util holds the small shared runtime helpers behind `ccmorph-core util <verb>`,
// process tables, daemon locks, and transcript tail reads.
package util

import "io"

// Verb is one `ccmorph-core util <verb>` handler.
type Verb = func(args []string, in io.Reader, out, errw io.Writer) int
