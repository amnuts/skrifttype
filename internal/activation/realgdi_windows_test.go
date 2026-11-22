//go:build windows

package activation_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/amnuts/skrifttype/internal/activation"
	"github.com/amnuts/skrifttype/internal/store"
	"github.com/amnuts/skrifttype/internal/winfont"
)

// TestRealGDI_RestoreKeepAdoptUnload drives the real Windows font table
// with private copies of system fonts. Opt in with SKRIFT_REAL_GDI=1: it
// changes the session's font table (and cleans up) and is slow, because
// Windows paces public font changes at ~200 ms each.
func TestRealGDI_RestoreKeepAdoptUnload(t *testing.T) {
	if os.Getenv("SKRIFT_REAL_GDI") == "" {
		t.Skip("set SKRIFT_REAL_GDI=1 to run against the real font table")
	}
	const n = 8
	f := setup(t)
	gdi := winfont.NewGDI()
	src, err := os.ReadFile(filepath.Join(os.Getenv("WINDIR"), "Fonts", "arial.ttf"))
	if err != nil {
		t.Skip(err)
	}
	dir, err := os.MkdirTemp("", "skrifttype-realgdi-")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var paths []string
	for i := range n {
		p := filepath.Join(dir, fmt.Sprintf("realgdi-%d.ttf", i))
		if err := os.WriteFile(p, src, 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
		ids = append(ids, f.font(t, p, func(x *store.Font) { x.Family = fmt.Sprintf("RealGDI %d", i) }))
	}
	t.Cleanup(func() {
		for _, p := range paths {
			for i := 0; i < 32 && gdi.RemoveFontResource(p) == nil; i++ {
			}
		}
		_ = gdi.BroadcastFontChange()
		_ = os.RemoveAll(dir)
	})
	if _, err := f.st.AddActivations(f.ctx, activation.ManualSource, ids); err != nil {
		t.Fatal(err)
	}
	newMgr := func() *activation.Manager {
		m := activation.New(f.st, gdi, nil)
		m.SetSessionID(func() string { return "real" })
		return m
	}
	loaded := func() int {
		c := 0
		for _, p := range paths {
			if ok, _ := gdi.IsLoaded(p); ok {
				c++
			}
		}
		return c
	}

	start := time.Now()
	first := newMgr()
	if failed, err := first.Restore(f.ctx, nil); err != nil || len(failed) > 0 {
		t.Fatalf("Restore: %v %v", failed, err)
	}
	t.Logf("cold restore of %d files: %v", n, time.Since(start))
	if got := loaded(); got != n {
		t.Fatalf("loaded %d/%d after restore", got, n)
	}

	start = time.Now()
	if err := first.Detach(); err != nil {
		t.Fatal(err)
	}
	t.Logf("quit keeping fonts: %v", time.Since(start))

	start = time.Now()
	second := newMgr()
	if _, err := second.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	adopt := time.Since(start)
	t.Logf("restore adopting %d kept files: %v", n, adopt)
	if adopt > time.Duration(n)*50*time.Millisecond {
		t.Errorf("adopting took %v; it should not reload fonts", adopt)
	}

	start = time.Now()
	if err := second.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	t.Logf("quit unloading %d files: %v", n, time.Since(start))
	if got := loaded(); got != 0 {
		t.Errorf("%d files still loaded after UnloadAll", got)
	}
}
