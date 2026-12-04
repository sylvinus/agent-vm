package limaembed

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// Runs writing at once, as two first starts after an upgrade do: no run fails,
// a reader never sees a partial file, and no temporary file is left.
func TestWriteIfChangedConcurrent(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "agent")
	for round := 0; round < 20; round++ {
		os.Remove(dst)
		want := bytes.Repeat([]byte{byte('a' + round)}, 1<<20)
		var torn atomic.Bool
		stop := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			// Windows refuses to replace a file open for reading.
			if runtime.GOOS == "windows" {
				return
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got, err := os.ReadFile(dst); err == nil && !bytes.Equal(got, want) {
					torn.Store(true)
				}
			}
		}()
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := writeIfChanged(dst, want); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		close(stop)
		<-readerDone
		if torn.Load() {
			t.Fatalf("round %d: a partial file was read", round)
		}
		if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("round %d: %d bytes, %v", round, len(got), err)
		}
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("left in the folder: %v", es)
	}
}
