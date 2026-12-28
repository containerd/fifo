//go:build linux

/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package fifo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFifoCloseAfterRm(t *testing.T) {
	tmpdir, err := os.MkdirTemp("", "fifos")
	assert.NoError(t, err)
	defer os.RemoveAll(tmpdir)

	leakCheckWg = &sync.WaitGroup{}
	defer func() {
		leakCheckWg = nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	f, err := OpenFifo(ctx, filepath.Join(tmpdir, "f0"), syscall.O_RDONLY|syscall.O_CREAT|syscall.O_NONBLOCK, 0o600)
	assert.NoError(t, err)

	err = os.RemoveAll(filepath.Join(tmpdir, "f0"))
	assert.NoError(t, err)

	cerr := make(chan error)

	go func() {
		b := make([]byte, 32)
		_, err := f.Read(b)
		cerr <- err
	}()

	select {
	case err := <-cerr:
		t.Fatalf("read should have blocked, but got %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	err = f.Close()
	assert.NoError(t, err)

	select {
	case err := <-cerr:
		assert.EqualError(t, err, "reading from a closed fifo")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("read should have been unblocked")
	}

	assert.NoError(t, checkWgDone(leakCheckWg))

	cancel()
	ctx, cancel = context.WithCancel(context.Background())

	cerr = make(chan error)
	go func() {
		_, err = OpenFifo(ctx, filepath.Join(tmpdir, "f1"), syscall.O_WRONLY|syscall.O_CREAT, 0o600)
		cerr <- err
	}()

	select {
	case err := <-cerr:
		t.Fatalf("open should have blocked, but got %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	err = os.RemoveAll(filepath.Join(tmpdir, "f1"))
	cancel()

	select {
	case err := <-cerr:
		assert.EqualError(t, err, "context canceled")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("open should have been unblocked")
	}

	assert.NoError(t, checkWgDone(leakCheckWg))
}

func TestConcurrentCloseDoesNotReopenReusedFD(t *testing.T) {
	const workers = 16

	var lim syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim))
	const defaultHeldFDs = 4096
	maxHeldFDs := uint64(defaultHeldFDs)
	if half := lim.Cur / 2; half < maxHeldFDs {
		maxHeldFDs = half
	}

	root := t.TempDir()
	var stop atomic.Bool
	var wg sync.WaitGroup

	fail := func(format string, args ...any) {
		t.Errorf(format, args...)
		stop.Store(true)
	}

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(2)

		// Open a non-blocking fifo whose peer never connects, then trigger
		// context cancellation and Close() concurrently (matching containerd's
		// io.Cancel(); io.Wait(); io.Close() teardown of a failed exec).
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				ctx, cancel := context.WithCancel(context.Background())
				path := filepath.Join(root, fmt.Sprintf("cancel-%d-%d", w, i))
				f, err := OpenFifo(ctx, path, syscall.O_RDONLY|syscall.O_CREAT|syscall.O_NONBLOCK, 0o600)
				if err != nil {
					cancel()
					fail("open fifo: %v", err)
					return
				}
				cancel()
				_ = f.Close()
				_ = os.Remove(path)
			}
		}()

		// Open a fifo whose write side is never opened; Read must stay blocked
		// until Close() and return ErrReadClosed rather than EOF from a stray
		// reverse open on a reused fd number.
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				path := filepath.Join(root, fmt.Sprintf("victim-%d-%d", w, i))
				f, err := OpenFifo(context.Background(), path, syscall.O_RDONLY|syscall.O_CREAT|syscall.O_NONBLOCK, 0o600)
				if err != nil {
					fail("open victim fifo: %v", err)
					return
				}
				readErr := make(chan error, 1)
				go func() {
					var buf [1]byte
					_, rerr := f.Read(buf[:])
					readErr <- rerr
				}()
				time.Sleep(5 * time.Millisecond)
				_ = f.Close()
				if rerr := <-readErr; !errors.Is(rerr, ErrReadClosed) {
					fail("victim fifo %s read returned %v, want %v", path, rerr, ErrReadClosed)
				}
				_ = os.Remove(path)
			}
		}()
	}

	// Growing the process fd table forces open(2) to stall across RCU grace
	// periods while allocating an fd, widening the window between handle.Path()
	// and reverse os.OpenFile("/proc/self/fd/<n>").
	held := make([]*os.File, 0, maxHeldFDs)
	defer func() {
		for _, f := range held {
			_ = f.Close()
		}
	}()
	for i := uint64(0); i < maxHeldFDs && !stop.Load(); i++ {
		f, err := os.Open(os.DevNull)
		if err != nil {
			fail("open %s: %v", os.DevNull, err)
			break
		}
		held = append(held, f)
		time.Sleep(100 * time.Microsecond)
	}

	stop.Store(true)
	wg.Wait()
}
