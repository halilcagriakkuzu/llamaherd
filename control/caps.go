// caps.go — which spellings of version-dependent flags a llama-server binary
// accepts. llama.cpp replaced --mlock / --no-mmap with --load-mode, and a
// binary rejects the flag it does not know, so the launch must match it.
package control

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ServerCaps lists the flag variants a llama-server build understands. The
// zero value describes a current build.
type ServerCaps struct {
	// LegacyLoadFlags: the binary predates --load-mode and still takes
	// --mlock / --no-mmap.
	LegacyLoadFlags bool
}

type capsEntry struct {
	mtime time.Time
	caps  ServerCaps
}

var (
	capsMu    sync.Mutex
	capsCache = map[string]capsEntry{}
)

// ProbeCaps reads `llama-server --help` once per binary (and again when the
// file changes) to learn its flag variants. Any failure returns the zero
// value, i.e. a current build.
func ProbeCaps(bin string) ServerCaps {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return ServerCaps{}
	}
	var mtime time.Time
	if st, err := os.Stat(bin); err == nil {
		mtime = st.ModTime()
	}
	capsMu.Lock()
	if e, ok := capsCache[bin]; ok && e.mtime.Equal(mtime) {
		capsMu.Unlock()
		return e.caps
	}
	capsMu.Unlock()

	name, args := bin, []string{"--help"}
	if w, ok := ParseWSLBin(bin); ok {
		name, args = w.Run(w.Path, "--help")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, name, args...).CombinedOutput()
	caps := capsFromHelp(string(out))

	capsMu.Lock()
	capsCache[bin] = capsEntry{mtime: mtime, caps: caps}
	capsMu.Unlock()
	return caps
}

// capsFromHelp derives the flag variants from --help text.
func capsFromHelp(help string) ServerCaps {
	return ServerCaps{
		LegacyLoadFlags: !strings.Contains(help, "--load-mode") &&
			(strings.Contains(help, "--no-mmap") || strings.Contains(help, "--mlock")),
	}
}
