package cli

// The controllers own CLI behavior and share the state of a single launch.
type verbFlow struct{ l *launcher }
type addFlow struct{ l *launcher }
type doctorFlow struct{ l *launcher }
type sessionRunner struct{ l *launcher }
type contextProjector struct{ l *launcher }

func (l *launcher) verbs() *verbFlow       { return &verbFlow{l: l} }
func (l *launcher) adder() *addFlow        { return &addFlow{l: l} }
func (l *launcher) doctor() *doctorFlow    { return &doctorFlow{l: l} }
func (l *launcher) runner() *sessionRunner { return &sessionRunner{l: l} }
func (l *launcher) ctx() *contextProjector { return &contextProjector{l: l} }
