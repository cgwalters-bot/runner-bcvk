package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
)

type namespaceHold struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output io.ReadCloser
	done   chan struct{}
	err    error // read only after done is closed
}

// Take a Podman reference to the namespace that owns the firewall table.
// Ready holds it across VM attachment; Close releases it after network removal.
// ctx bounds only the setup: a hold that came up outlives it.
func holdNamespace(ctx context.Context, podmanOptions ...string) (*namespaceHold, error) {
	args := append(slices.Clone(podmanOptions), "unshare", "--rootless-netns", "sh", "-c", "printf 'R'; exec cat >/dev/null")
	cmd := exec.Command("podman", args...)
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, fmt.Errorf("holding Podman network namespace: %w", err)
	}
	h := &namespaceHold{cmd: cmd, input: input, output: output, done: make(chan struct{})}
	ready := make(chan bool, 1)
	go func() {
		var marker [1]byte
		_, err := io.ReadFull(output, marker[:])
		ready <- err == nil && marker[0] == 'R'
		h.err = cmd.Wait()
		close(h.done)
	}()
	select {
	case ok := <-ready:
		if ok {
			return h, nil
		}
		h.kill()
		return nil, errors.New("Podman did not enter its rootless network namespace")
	case <-ctx.Done():
		h.kill()
		return nil, fmt.Errorf("holding Podman network namespace: %w", ctx.Err())
	}
}

func (h *namespaceHold) exited() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// release asks the hold to end and, if it has not by the deadline, kills it.
// Either way it has been reaped when release returns.
func (h *namespaceHold) release(ctx context.Context) error {
	h.input.Close()
	select {
	case <-h.done:
		return h.err
	case <-ctx.Done():
		h.kill()
		return fmt.Errorf("releasing Podman network namespace: %w", ctx.Err())
	}
}

// kill ends a stalled or failed hold and waits until it is reaped. Closing
// stdout unblocks the reader even if a child of Podman still holds the pipe.
func (h *namespaceHold) kill() {
	h.input.Close()
	h.output.Close()
	h.cmd.Process.Kill()
	<-h.done
}
