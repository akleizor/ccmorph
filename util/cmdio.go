package util

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// CmdPipeDrainGrace is how long Drain waits for a child's stdout/stderr pipe to
// reach EOF after the direct child has exited. Normal output reaches EOF at
// once; a descendant that inherited the write end can keep it open for its own
// lifetime, so Drain closes the read ends after this bound instead of tying
// Wait or shutdown to that descendant.
const CmdPipeDrainGrace = 100 * time.Millisecond

// CmdPipes holds the parent ends of the pipes StartCommand drained for a
// command. The child receives explicit *os.File descriptors, never an
// os/exec-managed copy goroutine: cmd.Wait returns when the direct child exits,
// even if a descendant inherited a descriptor and still holds the pipe open.
type CmdPipes struct {
	readers []*os.File
	done    chan struct{}
}

func newCmdPipes() *CmdPipes {
	return &CmdPipes{done: make(chan struct{})}
}

func (p *CmdPipes) add(reader *os.File, writer io.Writer, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer reader.Close()
		_, _ = io.Copy(writer, reader)
	}()
	p.readers = append(p.readers, reader)
}

// StartCommand starts cmd with stdout and stderr drained by own pipe
// goroutines and write ends passed as *os.File, so os/exec never installs its
// own copy goroutine whose EOF cmd.Wait would wait for. A nil writer leaves
// that stream as cmd already set it. The parent write ends are closed as soon
// as Start succeeds; the caller Drain or Closes the returned handle.
func StartCommand(cmd *exec.Cmd, stdout, stderr io.Writer) (*CmdPipes, error) {
	var (
		wg   sync.WaitGroup
		wr   []*os.File
		done = newCmdPipes()
	)
	attach := func(w io.Writer) (*os.File, error) {
		if w == nil {
			return nil, nil
		}
		if f, ok := w.(*os.File); ok {
			return f, nil
		}
		r, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		wr = append(wr, pw)
		done.add(r, w, &wg)
		return pw, nil
	}
	closeAll := func() {
		for _, f := range wr {
			_ = f.Close()
		}
		for _, r := range done.readers {
			_ = r.Close()
		}
		wg.Wait()
	}
	if stdout != nil {
		f, err := attach(stdout)
		if err != nil {
			closeAll()
			return nil, err
		}
		cmd.Stdout = f
	}
	if stderr != nil {
		f, err := attach(stderr)
		if err != nil {
			closeAll()
			return nil, err
		}
		cmd.Stderr = f
	}
	go func() {
		wg.Wait()
		close(done.done)
	}()
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, err
	}
	for _, f := range wr {
		_ = f.Close()
	}
	return done, nil
}

// StartCommandCombined starts cmd with stdout and stderr sharing one pipe and
// one drainer, preserving their combined order for callers that used
// CombinedOutput. A nil writer leaves both streams as cmd already set them.
func StartCommandCombined(cmd *exec.Cmd, w io.Writer) (*CmdPipes, error) {
	if w == nil {
		return StartCommand(cmd, nil, nil)
	}
	if f, ok := w.(*os.File); ok {
		cmd.Stdout, cmd.Stderr = f, f
		return StartCommand(cmd, nil, nil)
	}
	r, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	done := newCmdPipes()
	done.add(r, w, &wg)
	go func() {
		wg.Wait()
		close(done.done)
	}()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = r.Close()
		wg.Wait()
		return nil, err
	}
	_ = pw.Close()
	return done, nil
}

// Drain waits for both pipe drainers to reach EOF, closing the read ends once
// grace has passed so a descriptor a descendant inherited cannot hold the
// caller past that bound. It returns after the drain goroutines have stopped.
func (p *CmdPipes) Drain(grace time.Duration) {
	if p == nil {
		return
	}
	if grace > 0 {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-p.done:
			return
		case <-t.C:
		}
	}
	for _, r := range p.readers {
		_ = r.Close()
	}
	<-p.done
}

// Close closes the read ends now and waits for the drain goroutines to stop.
func (p *CmdPipes) Close() {
	if p == nil {
		return
	}
	for _, r := range p.readers {
		_ = r.Close()
	}
	<-p.done
}

// RunCommandOutput runs cmd with stdout captured and stderr drained to errw.
// It returns stdout and cmd's error, waiting at most CmdPipeDrainGrace for a
// descendant-held output pipe after cmd.Wait returns.
func RunCommandOutput(cmd *exec.Cmd, errw io.Writer) ([]byte, error) {
	var out bytes.Buffer
	pipes, err := StartCommand(cmd, &out, errw)
	if err != nil {
		return nil, err
	}
	err = cmd.Wait()
	pipes.Drain(CmdPipeDrainGrace)
	return out.Bytes(), err
}
