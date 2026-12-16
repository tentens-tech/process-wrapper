package process

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// commandOutput forwards stdout and stderr of a command through pipes the
// wrapper owns. Unlike cmd.StdoutPipe, cmd.Wait doesn't close their read
// ends, so the output that is still buffered in the pipes when the command
// exits is read to the end before the wrapper goes on, e.g. exits
type commandOutput struct {
	readers [2]*os.File
	writers [2]*os.File
	done    sync.WaitGroup
}

// newCommandOutput connects the stdout and stderr of cmd to new pipes
func newCommandOutput(cmd *exec.Cmd) (*commandOutput, error) {
	o := &commandOutput{}
	for i, name := range []string{"stdout", "stderr"} {
		r, w, err := os.Pipe()
		if err != nil {
			o.close()
			return nil, fmt.Errorf("cannot connect command %v, %w", name, err)
		}
		o.readers[i], o.writers[i] = r, w
	}
	cmd.Stdout, cmd.Stderr = o.writers[0], o.writers[1]
	return o, nil
}

// closeWriters closes the write ends of the wrapper, once the command has
// started with its own copies
func (o *commandOutput) closeWriters() {
	for i, w := range o.writers {
		if w != nil {
			_ = w.Close()
			o.writers[i] = nil
		}
	}
}

// forward logs the output of the command until the pipes are closed
func (o *commandOutput) forward(c *Command, pid int) {
	for _, r := range o.readers {
		o.done.Add(1)
		go func(b *bufio.Reader) {
			defer o.done.Done()
			c.ProcessOutput(b, pid)
		}(bufio.NewReaderSize(r, MaxOutputLineBytes))
	}
}

// wait waits until the output is read to the end, at most timeout, and
// reports whether it was
func (o *commandOutput) wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		o.done.Wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// close closes the pipes: a forward goroutine still reading returns
func (o *commandOutput) close() {
	o.closeWriters()
	for i, r := range o.readers {
		if r != nil {
			_ = r.Close()
			o.readers[i] = nil
		}
	}
}
