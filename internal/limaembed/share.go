package limaembed

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// What Lima finds in <prefix>/share/lima next to limactl: the guest agent and
// the templates. Put in by the Makefile; see assets/README.
//
//go:embed all:assets
var assets embed.FS

// Share is Lima's share/lima, written out of the binary.
type Share struct {
	// Dir holds templates/ and the guest agent.
	Dir string
	// GuestAgent is the guest agent for Linux guests of this host's
	// architecture, gzipped: Lima decompresses it.
	GuestAgent string
}

// Templates is where Lima reads templates from (LIMA_TEMPLATES_PATH).
func (s *Share) Templates() string {
	return filepath.Join(s.Dir, "templates")
}

// ErrNoAssets is returned by WriteShare when agent-vm was built without
// the guest agent (`go build` instead of `make`).
var ErrNoAssets = errors.New("this agent-vm was built without Lima's guest agent: build it with make")

// WriteShare writes the embedded files into dir/share/lima, each one that is
// missing or differs from the embedded copy, and returns where they are. The
// files are checked on every call: a damaged guest agent never reaches a VM.
func WriteShare(dir string) (*Share, error) {
	agent := "lima-guestagent.Linux-" + guestArch() + ".gz"
	if _, err := fs.Stat(assets, "assets/"+agent); err != nil {
		return nil, ErrNoAssets
	}
	share := filepath.Join(dir, "share", "lima")
	err := fs.WalkDir(assets, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, "assets"), "/")
		if rel == "README" {
			return nil
		}
		dst := filepath.Join(share, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		want, err := assets.ReadFile(p)
		if err != nil {
			return err
		}
		return writeIfChanged(dst, want)
	})
	if err != nil {
		return nil, fmt.Errorf("writing Lima's files to %s: %w", share, err)
	}
	return &Share{Dir: share, GuestAgent: filepath.Join(share, agent)}, nil
}

func writeIfChanged(dst string, want []byte) error {
	if have, err := os.ReadFile(dst); err == nil && sha256.Sum256(have) == sha256.Sum256(want) {
		return nil
	}
	// A name of its own: two first starts after an upgrade write at once, and
	// one must not rename the other's half-written file.
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	_, werr := f.Write(want)
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(f.Name())
		return err
	}
	// Windows refuses to replace a file another run has open, reading it
	// above: tried again for a while, as Go's own tools do, unless that run
	// put the same content there.
	for i := 0; ; i++ {
		err := os.Rename(f.Name(), dst)
		if err == nil {
			return nil
		}
		if have, rerr := os.ReadFile(dst); rerr == nil && bytes.Equal(have, want) {
			os.Remove(f.Name())
			return nil
		}
		if runtime.GOOS != "windows" || i == 100 {
			os.Remove(f.Name())
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// guestArch is this host's architecture as Lima names guest agents.
func guestArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}
