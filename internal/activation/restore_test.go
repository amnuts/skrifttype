package activation_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/amnuts/skrifttype/internal/activation"
	"github.com/amnuts/skrifttype/internal/store"
)

// process simulates a fresh skrifttype process in logon session sess,
// sharing the fixture's store and (unless the session changed) its GDI.
func (f *fixture) process(sess string) *activation.Manager {
	m := activation.New(f.st, f.gdi, nil)
	m.SetSessionID(func() string { return sess })
	return m
}

func (f *fixture) resetCalls() { f.gdi.adds, f.gdi.removes, f.gdi.broadcasts = nil, nil, 0 }

func TestRestore_AfterCleanExitTouchesOnlyWantedFiles(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	f.font(t, `D:\f\b.ttf`)
	if _, err := f.st.AddActivationSource(f.ctx, a, activation.ManualSource); err != nil {
		t.Fatal(err)
	}
	first := f.process("s1")
	if _, err := first.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := first.UnloadAll(); err != nil {
		t.Fatal(err)
	}

	f.resetCalls()
	second := f.process("s1")
	if _, err := second.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.gdi.adds, []string{`D:\f\a.ttf`}) || len(f.gdi.removes) != 0 {
		t.Errorf("adds=%v removes=%v, want only a.ttf added and no sweep", f.gdi.adds, f.gdi.removes)
	}
	if f.gdi.broadcasts != 1 {
		t.Errorf("broadcasts = %d, want 1", f.gdi.broadcasts)
	}
}

func TestRestore_AfterKilledRunLoadsEachFileOnce(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	b := f.font(t, `D:\f\b.ttf`)
	if _, err := f.st.AddActivationSource(f.ctx, a, activation.ManualSource); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddActivationSource(f.ctx, b, activation.ManualSource); err != nil {
		t.Fatal(err)
	}
	killed := f.process("s1")
	if _, err := killed.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The killed run had also loaded b, which is no longer wanted.
	if _, err := f.st.ClearActivations(f.ctx, []int64{b}); err != nil {
		t.Fatal(err)
	}
	// No UnloadAll: the process was killed.

	next := f.process("s1")
	if _, err := next.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 1 {
		t.Errorf("a.ttf refs = %d, want 1 (no stacked reference)", f.gdi.refs[`D:\f\a.ttf`])
	}
	if f.gdi.refs[`D:\f\b.ttf`] != 0 {
		t.Errorf("b.ttf refs = %d, want 0 (stale load swept)", f.gdi.refs[`D:\f\b.ttf`])
	}
	if err := next.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	if got := f.gdi.loadedPaths(); len(got) != 0 {
		t.Errorf("after quit still loaded: %v", got)
	}

	// That exit was clean, so the launch after it needs no sweep.
	f.resetCalls()
	if _, err := f.process("s1").Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.gdi.removes) != 0 {
		t.Errorf("removes after a clean exit = %v, want none", f.gdi.removes)
	}
}

func TestRestore_NewLogonSessionSkipsSweep(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	f.font(t, `D:\f\b.ttf`)
	if _, err := f.st.AddActivationSource(f.ctx, a, activation.ManualSource); err != nil {
		t.Fatal(err)
	}
	if _, err := f.process("s1").Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	// Killed, then the user logged off: Windows dropped every font.
	f.gdi = newFakeGDI()
	m := f.process("s2")
	if _, err := m.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.gdi.removes) != 0 || !reflect.DeepEqual(f.gdi.adds, []string{`D:\f\a.ttf`}) {
		t.Errorf("adds=%v removes=%v, want a.ttf added and no sweep", f.gdi.adds, f.gdi.removes)
	}
}

func TestRestore_WithoutMarkerSweepsLeftovers(t *testing.T) {
	f := setup(t)
	f.font(t, `D:\f\old.ttf`)
	// Loaded twice by an older build that kept no marker.
	_, _ = f.gdi.AddFontResource(`D:\f\old.ttf`)
	_, _ = f.gdi.AddFontResource(`D:\f\old.ttf`)
	if _, err := f.process("s1").Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.gdi.loadedPaths(); len(got) != 0 {
		t.Errorf("leftovers still loaded: %v", got)
	}
}

func TestRestore_ReportsProgress(t *testing.T) {
	f := setup(t)
	var ids []int64
	for i := 0; i < 70; i++ {
		ids = append(ids, f.font(t, fmt.Sprintf(`D:\f\%03d.ttf`, i)))
	}
	if _, err := f.st.AddActivations(f.ctx, activation.ManualSource, ids); err != nil {
		t.Fatal(err)
	}
	m := f.process("s1")
	var got []activation.RestoreStatus
	if _, err := m.Restore(f.ctx, func(st activation.RestoreStatus) { got = append(got, st) }); err != nil {
		t.Fatal(err)
	}
	if len(got) < 3 || !got[0].Running {
		t.Fatalf("statuses = %+v, want a running start and batch updates", got)
	}
	last := got[len(got)-1]
	if last.Running || last.Done != 70 || last.Total != 70 {
		t.Errorf("final status = %+v, want finished 70/70", last)
	}
	if m.RestoreStatus() != last {
		t.Errorf("RestoreStatus() = %+v, want %+v", m.RestoreStatus(), last)
	}
	if len(f.gdi.adds) != 70 || f.gdi.broadcasts != 1 {
		t.Errorf("adds=%d broadcasts=%d, want 70 and 1", len(f.gdi.adds), f.gdi.broadcasts)
	}
}

func TestRestore_DeactivationDuringRestoreWins(t *testing.T) {
	f := setup(t)
	var ids []int64
	for i := 0; i < 70; i++ {
		ids = append(ids, f.font(t, fmt.Sprintf(`D:\f\%03d.ttf`, i)))
	}
	if _, err := f.st.AddActivations(f.ctx, activation.ManualSource, ids); err != nil {
		t.Fatal(err)
	}
	m := f.process("s1")
	late := ids[len(ids)-1] // in the last batch
	turnedOff := false
	_, err := m.Restore(f.ctx, func(st activation.RestoreStatus) {
		// The callback runs between batches without the lock, like a
		// frontend call arriving mid-restore.
		if st.Running && st.Done > 0 && !turnedOff {
			turnedOff = true
			if _, err := m.Deactivate(f.ctx, late); err != nil {
				t.Error(err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\069.ttf`] != 0 {
		t.Error("font switched off during the restore was loaded anyway")
	}
	if len(f.gdi.loadedPaths()) != 69 {
		t.Errorf("loaded %d, want 69", len(f.gdi.loadedPaths()))
	}
}

func TestUnloadAll_ClosesManager(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	if err := f.m.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ActivateManual(f.ctx, a); !errors.Is(err, activation.ErrClosed) {
		t.Errorf("ActivateManual after UnloadAll: err = %v, want ErrClosed", err)
	}
	if _, err := f.m.Reconcile(f.ctx); err != nil && !errors.Is(err, activation.ErrClosed) {
		t.Errorf("Reconcile after UnloadAll: %v", err)
	}
	if len(f.gdi.adds) != 0 {
		t.Errorf("loaded after UnloadAll: %v", f.gdi.adds)
	}
	if active, _ := f.st.IsActive(f.ctx, a); active {
		t.Error("intent changed after UnloadAll")
	}
}

func TestSharedFileStaysLoadedWhileAnyFaceIsActive(t *testing.T) {
	f := setup(t)
	ttc := `D:\f\pair.ttc`
	a := f.font(t, ttc, func(x *store.Font) { x.Format = "ttc"; x.FaceIndex = 0 })
	b := f.font(t, ttc, func(x *store.Font) { x.Format = "ttc"; x.FaceIndex = 1; x.Subfamily = "Bold" })
	if _, err := f.m.ActivateManual(f.ctx, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.DeactivateManual(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[ttc] != 1 {
		t.Fatalf("refs = %d after dropping one face, want 1", f.gdi.refs[ttc])
	}
	if _, err := f.m.DeactivateManual(f.ctx, b); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[ttc] != 0 {
		t.Errorf("refs = %d after dropping both faces, want 0", f.gdi.refs[ttc])
	}
	if len(f.gdi.adds) != 1 {
		t.Errorf("adds = %v, want the shared file added once", f.gdi.adds)
	}
}

func TestBulkActivate_ReportsProgressAndBroadcastsOnce(t *testing.T) {
	f := setup(t)
	var ids []int64
	for i := 0; i < 100; i++ {
		ids = append(ids, f.font(t, fmt.Sprintf(`D:\f\%03d.ttf`, i)))
	}
	var last [2]int
	calls := 0
	ctx := activation.WithProgress(f.ctx, func(done, total int) { calls++; last = [2]int{done, total} })
	d, err := f.m.ActivateManual(ctx, ids...)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Loaded) != 100 || len(f.gdi.adds) != 100 || f.gdi.broadcasts != 1 {
		t.Errorf("loaded=%d adds=%d broadcasts=%d, want 100, 100, 1", len(d.Loaded), len(f.gdi.adds), f.gdi.broadcasts)
	}
	if calls < 2 || last != [2]int{100, 100} {
		t.Errorf("progress calls=%d last=%v, want several ending at 100/100", calls, last)
	}

	f.resetCalls()
	d, err = f.m.Deactivate(f.ctx, ids...)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Unloaded) != 100 || len(f.gdi.removes) != 100 || f.gdi.broadcasts != 1 {
		t.Errorf("unloaded=%d removes=%d broadcasts=%d, want 100, 100, 1", len(d.Unloaded), len(f.gdi.removes), f.gdi.broadcasts)
	}
}

func TestDetach_NextLaunchAdoptsWithoutReloading(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	b := f.font(t, `D:\f\b.ttf`)
	if _, err := f.st.AddActivations(f.ctx, activation.ManualSource, []int64{a, b}); err != nil {
		t.Fatal(err)
	}
	first := f.process("s1")
	if _, err := first.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := first.Detach(); err != nil {
		t.Fatal(err)
	}
	if got := f.gdi.loadedPaths(); len(got) != 2 {
		t.Fatalf("Detach unloaded fonts: loaded = %v", got)
	}
	if _, err := first.ActivateManual(f.ctx, a); !errors.Is(err, activation.ErrClosed) {
		t.Errorf("after Detach: err = %v, want ErrClosed", err)
	}

	// b was switched off elsewhere while the app was closed (e.g. its
	// file went missing): the next launch must unload it.
	if err := f.st.MarkFontUnavailable(f.ctx, b); err != nil {
		t.Fatal(err)
	}
	f.resetCalls()
	next := f.process("s1")
	if _, err := next.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.gdi.adds) != 0 {
		t.Errorf("adds = %v, want none (adopted)", f.gdi.adds)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 1 || f.gdi.refs[`D:\f\b.ttf`] != 0 {
		t.Errorf("refs = %v, want a=1 b=0", f.gdi.refs)
	}
	// Adopted fonts are fully unloaded on a normal quit.
	if err := next.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	if got := f.gdi.loadedPaths(); len(got) != 0 {
		t.Errorf("after UnloadAll: loaded = %v", got)
	}
}

func TestProbeUnavailable_FallsBackAndStillUnloadsEverything(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	_, _ = f.gdi.AddFontResource(`D:\f\a.ttf`) // left by an earlier run
	f.gdi.probeErr = true
	if _, err := f.st.AddActivationSource(f.ctx, a, activation.ManualSource); err != nil {
		t.Fatal(err)
	}
	m := f.process("s1")
	if _, err := m.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	if got := f.gdi.loadedPaths(); len(got) != 0 {
		t.Errorf("stacked reference survived quit: refs = %v", f.gdi.refs)
	}
}

func TestGate_HoldsFontWorkUntilRestorePassesIt(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	m := f.process("s1")
	release := make(chan struct{})
	m.SetGate(func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	restored := make(chan error, 1)
	go func() { _, err := m.Restore(f.ctx, nil); restored <- err }()

	activated := make(chan error, 1)
	go func() { _, err := m.ActivateManual(f.ctx, a); activated <- err }()
	select {
	case err := <-activated:
		t.Fatalf("ActivateManual finished before the gate opened (err=%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	if active, _ := f.st.IsActive(f.ctx, a); !active {
		t.Error("intent should be recorded while font work waits")
	}
	if len(f.gdi.adds) != 0 {
		t.Fatalf("loaded before the gate opened: %v", f.gdi.adds)
	}
	close(release)
	if err := <-activated; err != nil {
		t.Fatal(err)
	}
	if err := <-restored; err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 1 {
		t.Errorf("refs = %d, want 1", f.gdi.refs[`D:\f\a.ttf`])
	}
}

func TestAfterCleanExit_OtherAppsReferenceIsLeftAlone(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	first := f.process("s1")
	if _, err := first.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := first.UnloadAll(); err != nil {
		t.Fatal(err)
	}
	// Another font manager loads the same file.
	_, _ = f.gdi.AddFontResource(`D:\f\a.ttf`)

	m := f.process("s1")
	if _, err := m.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ActivateManual(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 2 {
		t.Fatalf("refs = %d, want 2 (ours added, not adopted)", f.gdi.refs[`D:\f\a.ttf`])
	}
	if _, err := m.DeactivateManual(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 1 {
		t.Errorf("refs = %d, want 1 (the other app's reference kept)", f.gdi.refs[`D:\f\a.ttf`])
	}
}

func TestDetach_UnloadsHeldFontsNoLongerWanted(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	b := f.font(t, `D:\f\b.ttf`)
	if _, err := f.m.ActivateManual(f.ctx, a, b); err != nil {
		t.Fatal(err)
	}
	// Rows deleted (folder removed) before any reconcile ran.
	if err := f.st.DeleteFont(f.ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Detach(); err != nil {
		t.Fatal(err)
	}
	if f.gdi.refs[`D:\f\a.ttf`] != 1 || f.gdi.refs[`D:\f\b.ttf`] != 0 {
		t.Errorf("refs = %v, want a kept and b unloaded", f.gdi.refs)
	}
}

func TestGateError_DoesNotHoldFontWorkForever(t *testing.T) {
	f := setup(t)
	a := f.font(t, `D:\f\a.ttf`)
	m := f.process("s1")
	m.SetGate(func(context.Context) error { return errors.New("access denied") })
	if _, err := m.Restore(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := m.ActivateManual(f.ctx, a); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ActivateManual still waiting after the gate failed")
	}
}
