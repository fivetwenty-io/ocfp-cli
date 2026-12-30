package jobexec

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// genesisPipeBound is how many bytes a Genesis verb reads from one of
// genesis's output streams after genesis exits. It is far above what a pipe
// holds when genesis exits, so only a process that genesis left behind, and
// that keeps writing, reaches it.
const genesisPipeBound = 4 << 20

// genesisChunk is the most that one read takes from genesis's output.
const genesisChunk = 32 << 10

// outputEnd is how the relay of one output stream ended.
type outputEnd int

const (
	// outputDone means the output was read to its end, or could no longer
	// be written.
	outputDone outputEnd = iota

	// outputSilent means the output was still open and had nothing to read
	// for the grace after genesis exited.
	outputSilent

	// outputBound means the output reached the bound after genesis exited.
	outputBound

	// outputCut means the output was closed because the job had to end.
	outputCut
)

// relayOutput copies src to dst until src ends, and closes src. Once exited is
// closed it gives up after it has waited grace for output with none to read,
// or has read bound bytes. The time that dst takes is not counted, so a job
// log that is slow to write loses nothing. Once cut is closed it gives up
// after the write in hand, whatever is still to come.
func relayOutput(dst io.Writer, src io.ReadCloser, exited, cut <-chan struct{}, grace time.Duration, bound int) outputEnd {
	chunks := make(chan []byte)
	quit := make(chan struct{})

	defer close(quit)
	defer func() { _ = src.Close() }()

	// The reads run beside the writes, so that a wait for a chunk is a
	// wait for output and not for dst.
	go readChunks(src, chunks, quit)

	var (
		after  bool
		waited time.Duration
		read   int
	)

	for {
		var (
			chunk []byte
			ok    bool
		)

		if after {
			start := time.Now()

			var came bool

			chunk, ok, came = awaitChunk(chunks, cut, grace-waited)
			if !came && !isClosed(cut) {
				return outputSilent
			}

			waited += time.Since(start)
		} else {
			select {
			case chunk, ok = <-chunks:
			case <-cut:
			case <-exited:
				after = true

				continue
			}
		}

		// A chunk that is ready once the job has to end is not written.
		if isClosed(cut) {
			return outputCut
		}

		if !ok {
			return outputDone
		}

		// genesis can have exited while this chunk was ready.
		if !after {
			select {
			case <-exited:
				after = true
			default:
			}
		}

		if _, err := dst.Write(chunk); err != nil {
			return outputDone
		}

		if after {
			read += len(chunk)
			if read >= bound {
				return outputBound
			}
		}
	}
}

// awaitChunk waits up to d, or until cut is closed, for the next chunk. came
// is false when none did.
func awaitChunk(chunks <-chan []byte, cut <-chan struct{}, d time.Duration) (chunk []byte, ok, came bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case chunk, ok = <-chunks:
		return chunk, ok, true
	case <-cut:
		return nil, false, false
	case <-timer.C:
	}

	// A chunk that is ready by now was not waited for.
	select {
	case chunk, ok = <-chunks:
		return chunk, ok, true
	default:
		return nil, false, false
	}
}

// readChunks sends what it reads from src on chunks, and closes chunks when
// a read fails. It stops once quit is closed. The channel is unbuffered, so
// by the time a chunk is taken the one before it has been written, and two
// buffers are enough.
func readChunks(src io.Reader, chunks chan<- []byte, quit <-chan struct{}) {
	defer close(chunks)

	bufs := [2][]byte{make([]byte, genesisChunk), make([]byte, genesisChunk)}

	for i := 0; ; i = 1 - i {
		n, err := src.Read(bufs[i])
		if n > 0 {
			select {
			case chunks <- bufs[i][:n]:
			case <-quit:
				return
			}
		}

		if err != nil {
			return
		}
	}
}

// genesisPipes are the pipes that carry one command's output to its writers.
type genesisPipes struct {
	read, write []*os.File
	dst         []io.Writer
}

// pipeOutput gives cmd a pipe for its standard output and one for its
// standard error, or one for both when they go to the same writer. exec's
// own pipes count the time the writers take against its WaitDelay.
func pipeOutput(cmd *exec.Cmd, stdout, stderr io.Writer) (*genesisPipes, error) {
	p := &genesisPipes{}

	add := func(dst io.Writer) (*os.File, error) {
		r, w, err := os.Pipe()
		if err != nil {
			p.close()

			return nil, fmt.Errorf("make a pipe for a command's output: %w", err)
		}

		p.read, p.write, p.dst = append(p.read, r), append(p.write, w), append(p.dst, dst)

		return w, nil
	}

	out, err := add(stdout)
	if err != nil {
		return nil, err
	}

	cmd.Stdout, cmd.Stderr = out, out

	if !sameWriter(stdout, stderr) {
		errs, err := add(stderr)
		if err != nil {
			return nil, err
		}

		cmd.Stderr = errs
	}

	return p, nil
}

// sameWriter reports whether a and b are one writer. Writers of a type that
// cannot be compared are taken to be two.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() { _ = recover() }()

	return a == b
}

// started closes this process's copies of the ends that the command writes,
// once the command has its own or has failed to start.
func (p *genesisPipes) started() {
	for _, w := range p.write {
		_ = w.Close()
	}
}

// close closes every end.
func (p *genesisPipes) close() {
	p.started()

	for _, r := range p.read {
		_ = r.Close()
	}
}

// relay copies each pipe to its writer. The channel it returns gets how the
// streams ended once all have. exited is closed when the command has exited,
// and cut when the streams have to end.
func (p *genesisPipes) relay(exited, cut <-chan struct{}) <-chan []outputEnd {
	ends := make([]outputEnd, len(p.read))

	var wg sync.WaitGroup

	for i := range p.read {
		wg.Go(func() { ends[i] = relayOutput(p.dst[i], p.read[i], exited, cut, genesisPipeGrace, genesisPipeBound) })
	}

	done := make(chan []outputEnd, 1)

	go func() {
		wg.Wait()

		done <- ends
	}()

	return done
}
