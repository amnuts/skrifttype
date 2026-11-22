// Package activation is the orchestrator between the activations table
// (the source of truth for which fonts the user wants active) and the
// Win32 GDI font table (what is actually loaded right now).
//
// Every public operation follows the same shape (spec §6):
//
//  1. Commit the change of intent to the store.
//  2. Sync: for each file the change touches, compare whether it should
//     be loaded with whether this process holds it loaded, and issue
//     Add/Remove calls.
//  3. Broadcast WM_FONTCHANGE once at the end (and at most every couple
//     of seconds during a long operation, so other apps see fonts arrive).
//
// Windows throttles public font-table changes to about 200 ms each when
// they come back to back, so the manager avoids them wherever it can: a
// file that is already loaded in the session (left by an earlier run, or
// kept loaded across quit) is adopted rather than added again, and the
// lock is released after every real change, so a long operation (the
// launch restore, "activate all") holds up a toggle for at most one
// change. Each step re-reads the current intent for its files, so
// whichever operation commits its intent last wins. Reconcile is the full
// version of step 2 over every file: it is used on launch, after a
// rescan, and to retry failed loads.
package activation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/amnuts/skrifttype/internal/store"
	"github.com/amnuts/skrifttype/internal/winfont"
)

// FontError records one font the GDI layer failed to load.
type FontError struct {
	FontID int64
	Path   string
	Err    string
}

// Diff describes the effect of one operation on the global active set.
// Loaded / Unloaded are font IDs that gained their first / lost their
// last activation source. NoOp lists requested fonts whose state did
// not change. Failed lists fonts whose file GDI refused to load; they
// remain active in the store so the next reconcile retries them.
type Diff struct {
	Loaded   []int64
	Unloaded []int64
	NoOp     []int64
	Failed   []FontError
}

// ErrClosed is returned by operations attempted after UnloadAll or
// Detach: the process is quitting and must not load anything more.
var ErrClosed = errors.New("activation: manager is closed")

// batchSize is how many files one lock hold looks at. Windows throttles
// every public font-table change (a file's first load or last unload) to
// about 200 ms when they come back to back, whatever the file, and
// threads in one process cannot get around it; probes, reference bumps
// and no-op checks cost well under a millisecond. So a lock hold ends
// after one real change, or after batchSize files that needed none: an
// interactive toggle waits for at most one change.
const batchSize = 32

// broadcastEvery bounds how often a long operation broadcasts
// WM_FONTCHANGE before its final broadcast. Each broadcast makes every
// application re-enumerate its fonts, so they are kept rare.
const broadcastEvery = 2 * time.Second

// maxRefs bounds how many times one path is removed when unloading it:
// a file this process adopted, or that an older build loaded repeatedly,
// may hold several references, and each needs one removal.
const maxRefs = 32

// sessionKey is the preference holding the restore marker.
const sessionKey = "activation.session"

// sessionMarker records how the last run ended. GDI fonts outlive a
// killed process (until logoff), so a dirty marker means fonts may still
// be loaded that nothing wants. Kept means the run exited cleanly but
// left its fonts loaded on purpose (Detach); the next launch adopts them.
// Session (the logon session) is informational: an elevated and a normal
// run share one font table but not one logon session, so it does not
// decide anything.
type sessionMarker struct {
	Session string `json:"session"`
	Clean   bool   `json:"clean"`
	Kept    bool   `json:"kept,omitempty"`
}

// RestoreStatus reports the launch restore's progress in font files.
type RestoreStatus struct {
	Running bool
	Done    int
	Total   int
}

// Manager serialises activation changes. It is safe for concurrent use.
type Manager struct {
	store   *store.Store
	gdi     winfont.GDI
	log     *slog.Logger
	session func() string

	// gate, if set, runs at the start of Restore and blocks until this
	// process may touch the font table (an earlier instance may still be
	// unloading). ready is closed once it has passed, done once the
	// manager is closed; GDI work waits for ready.
	gate      func(context.Context) error
	ready     chan struct{}
	readyOnce sync.Once
	done      chan struct{}

	mu sync.Mutex
	// loaded is the set of absolute paths this process holds loaded:
	// added by it, or found already loaded and adopted. Each is held
	// once, regardless of how many font rows reference it. The value says
	// how to unload it: true removes every reference (its count is
	// unknown: adopted, or loaded while leftovers were possible), false
	// removes the one reference this process added.
	loaded map[string]bool
	// leftovers is true while fonts an earlier run loaded may still be in
	// the session (until Restore finds a clean, unloading exit). Only then
	// are already-loaded files adopted: otherwise a loaded library file
	// belongs to someone else, and is added and removed normally so their
	// reference is left alone.
	leftovers bool
	// closed is set by UnloadAll or Detach; nothing is loaded after it.
	closed bool
	// armed is set once Restore has recorded a dirty session marker;
	// only then may UnloadAll or Detach record a clean one.
	armed bool
	// sweepPending is true until Restore has checked every library file
	// for fonts an earlier run left loaded; the marker stays dirty until
	// then.
	sweepPending bool
	// unbroadcast is true when the font table changed since the last
	// WM_FONTCHANGE.
	unbroadcast   bool
	lastBroadcast time.Time

	statusMu sync.Mutex
	status   RestoreStatus
}

// New constructs a Manager. Pass winfont.NewGDI() in production.
func New(s *store.Store, gdi winfont.GDI, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{store: s, gdi: gdi, log: log, session: winfont.LogonSessionID, leftovers: true,
		ready: make(chan struct{}), done: make(chan struct{}), loaded: make(map[string]bool)}
	close(m.ready)
	return m
}

// SetSessionID overrides how the logon session is identified (tests).
func (m *Manager) SetSessionID(fn func() string) { m.session = fn }

// SetGate makes Restore call gate before it touches the font table, and
// holds all GDI work (intent is still recorded) until it returns. main
// uses it to wait for an earlier instance that is still unloading its
// fonts. Call before any other method.
func (m *Manager) SetGate(gate func(context.Context) error) {
	m.gate = gate
	m.ready = make(chan struct{})
}

// openReady lets held GDI work start (once; a no-op without a gate,
// where ready starts open).
func (m *Manager) openReady() {
	if m.gate == nil {
		return
	}
	m.readyOnce.Do(func() { close(m.ready) })
}

// waitReady blocks until GDI work may start.
func (m *Manager) waitReady(ctx context.Context) error {
	select {
	case <-m.ready:
		return nil
	case <-m.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ManualSource is the activation source for single-font toggles.
var ManualSource = store.ActivationSource{Kind: store.ActivationKindManual}

// CollectionSource is the activation source for a collection.
func CollectionSource(id int64) store.ActivationSource {
	return store.ActivationSource{Kind: store.ActivationKindCollection, SourceID: sql.NullInt64{Int64: id, Valid: true}}
}

// Progress receives how many of an operation's font files are synced.
type Progress func(done, total int)

type progressKey struct{}

// WithProgress returns a ctx that makes an operation report its GDI
// progress to fn as it goes. fn runs without the manager's lock held, so
// it may emit events.
func WithProgress(ctx context.Context, fn Progress) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

func progressFrom(ctx context.Context) Progress {
	fn, _ := ctx.Value(progressKey{}).(Progress)
	return fn
}

// ActivateManual adds a manual source for each font.
func (m *Manager) ActivateManual(ctx context.Context, fontIDs ...int64) (Diff, error) {
	ids := dedupe(fontIDs)
	var rejected []FontError
	var eligible []int64
	d, err := m.changeIntent(ctx, ids, func() (store.ActivationDiff, error) {
		var err error
		eligible, rejected, err = m.eligible(ctx, ids)
		if err != nil {
			return store.ActivationDiff{}, err
		}
		return m.store.AddActivations(ctx, ManualSource, eligible)
	})
	if err != nil {
		return Diff{}, err
	}
	failed, err := m.syncFonts(ctx, eligible)
	d.Failed = append(failed, rejected...)
	return d, err
}

// DeactivateManual removes the manual source from each font. Fonts
// still held by a collection stay loaded.
func (m *Manager) DeactivateManual(ctx context.Context, fontIDs ...int64) (Diff, error) {
	ids := dedupe(fontIDs)
	d, err := m.changeIntent(ctx, ids, func() (store.ActivationDiff, error) {
		return m.store.RemoveActivations(ctx, ManualSource, ids)
	})
	if err != nil {
		return Diff{}, err
	}
	d.Failed, err = m.syncFonts(ctx, ids)
	return d, err
}

// Deactivate turns each font off outright: it drops the manual source and
// every collection source, so the font unloads even while an active
// collection contains it. Switching the collection off and on again
// restores it.
func (m *Manager) Deactivate(ctx context.Context, fontIDs ...int64) (Diff, error) {
	ids := dedupe(fontIDs)
	d, err := m.changeIntent(ctx, ids, func() (store.ActivationDiff, error) {
		return m.store.ClearActivations(ctx, ids)
	})
	if err != nil {
		return Diff{}, err
	}
	d.Failed, err = m.syncFonts(ctx, ids)
	return d, err
}

// ActivateCollection marks the collection active and activates every
// eligible member.
func (m *Manager) ActivateCollection(ctx context.Context, collectionID int64) (Diff, error) {
	return m.collection(ctx, collectionID, func() error {
		return m.store.SetCollectionActive(ctx, collectionID, true)
	})
}

// DeactivateCollection marks the collection inactive and drops its
// activation source. Members also held manually or by another active
// collection stay loaded.
func (m *Manager) DeactivateCollection(ctx context.Context, collectionID int64) (Diff, error) {
	return m.collection(ctx, collectionID, func() error {
		return m.store.SetCollectionActive(ctx, collectionID, false)
	})
}

// SyncCollection re-applies a collection's activation source from its
// current membership. Call after membership changes; it is a no-op for
// inactive collections.
func (m *Manager) SyncCollection(ctx context.Context, collectionID int64) (Diff, error) {
	return m.collection(ctx, collectionID, nil)
}

// collection runs setActive (if any), then makes the collection's
// activation source match its membership and active flag.
func (m *Manager) collection(ctx context.Context, collectionID int64, setActive func() error) (Diff, error) {
	var members []int64
	var rejected []FontError
	var sd store.ActivationDiff
	m.mu.Lock()
	err := func() error {
		if m.closed {
			return ErrClosed
		}
		if setActive != nil {
			if err := setActive(); err != nil {
				return err
			}
		}
		c, err := m.store.GetCollection(ctx, collectionID)
		if err != nil {
			return fmt.Errorf("get collection %d: %w", collectionID, err)
		}
		if members, err = m.store.ListFontsInCollection(ctx, collectionID); err != nil {
			return err
		}
		var desired []int64
		if c.Active {
			if desired, rejected, err = m.eligible(ctx, members); err != nil {
				return err
			}
		}
		sd, err = m.store.ReplaceActivationSet(ctx, CollectionSource(collectionID), desired)
		return err
	}()
	m.mu.Unlock()
	if err != nil {
		return Diff{}, err
	}
	d := diffOf(sd, members)
	failed, err := m.syncFonts(ctx, union(members, union(sd.NewlyActive, sd.NewlyInactive)))
	d.Failed = append(failed, rejected...)
	return d, err
}

// changeIntent runs write under the lock (so intent changes are
// serialised against each other and against UnloadAll) and turns the
// store diff into a Diff for requested.
func (m *Manager) changeIntent(ctx context.Context, requested []int64, write func() (store.ActivationDiff, error)) (Diff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Diff{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return Diff{}, err
	}
	sd, err := write()
	if err != nil {
		return Diff{}, err
	}
	return diffOf(sd, requested), nil
}

func diffOf(sd store.ActivationDiff, requested []int64) Diff {
	d := Diff{Loaded: sd.NewlyActive, Unloaded: sd.NewlyInactive}
	changed := make(map[int64]struct{}, len(d.Loaded)+len(d.Unloaded))
	for _, id := range d.Loaded {
		changed[id] = struct{}{}
	}
	for _, id := range d.Unloaded {
		changed[id] = struct{}{}
	}
	for _, id := range dedupe(requested) {
		if _, ok := changed[id]; !ok {
			d.NoOp = append(d.NoOp, id)
		}
	}
	return d
}

// syncFonts syncs the files of the given fonts with the current intent.
func (m *Manager) syncFonts(ctx context.Context, fontIDs []int64) ([]FontError, error) {
	if len(fontIDs) == 0 {
		return nil, nil
	}
	paths, err := m.store.ListPathsOfFonts(ctx, fontIDs)
	if err != nil {
		return nil, err
	}
	return m.syncPaths(ctx, paths)
}

// Reconcile brings the GDI font table in line with the store without
// changing any intent: it loads every wanted file that is not loaded
// (retrying earlier failures) and unloads every loaded file that is no
// longer wanted. Use it after a rescan changes which files are
// available; on launch use Restore.
func (m *Manager) Reconcile(ctx context.Context) ([]FontError, error) {
	want, err := m.store.ListLoadableActivePaths(ctx)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(want))
	for _, p := range want {
		wanted[p] = struct{}{}
	}
	// The work list is a snapshot; each step re-checks intent, and
	// anything that changes meanwhile is synced by the operation that
	// changed it.
	var paths []string
	m.mu.Lock()
	for p := range wanted {
		if _, ok := m.loaded[p]; !ok {
			paths = append(paths, p)
		}
	}
	for p := range m.loaded {
		if _, ok := wanted[p]; !ok {
			paths = append(paths, p)
		}
	}
	m.mu.Unlock()
	sort.Strings(paths)
	return m.syncPaths(ctx, paths)
}

// syncPaths makes each path's load state match the current intent,
// releasing the lock after every real font-table change.
func (m *Manager) syncPaths(ctx context.Context, paths []string) ([]FontError, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if err := m.waitReady(ctx); err != nil {
		return nil, err
	}
	progress := progressFrom(ctx)
	start := time.Now()
	var failed []FontError
	var err error
	for i := 0; i < len(paths); {
		var n int
		if n, err = m.syncStep(ctx, paths[i:min(i+batchSize, len(paths))], start, &failed); err != nil {
			break
		}
		i += n
		if progress != nil {
			progress(i, len(paths))
		}
	}
	sortFailed(failed)
	// Announce whatever changed, even if the operation stopped early.
	if berr := m.flushBroadcast(); err == nil {
		err = berr
	}
	return failed, err
}

// syncStep syncs paths from the front of batch until it has made one
// real font-table change, and returns how many it handled (at least 1).
func (m *Manager) syncStep(ctx context.Context, batch []string, opStart time.Time, failed *[]FontError) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	want, err := m.store.ListLoadableActiveByPath(ctx, batch)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range batch {
		n++
		ids, wanted := want[p]
		_, held := m.loaded[p]
		var changed bool
		switch {
		case wanted && !held:
			changed = m.loadLocked(p, ids, failed)
		case !wanted && held:
			m.unloadLocked(p)
			changed = true
		}
		if changed {
			break
		}
	}
	// A long operation lets other apps see progress now and then.
	if m.unbroadcast && time.Since(laterOf(opStart, m.lastBroadcast)) >= broadcastEvery {
		if err := m.broadcastLocked(); err != nil {
			m.log.Warn("activation: broadcast", "err", err)
		}
	}
	return n, nil
}

// loadLocked makes p loaded and held. While leftovers are possible, a
// file already in the session's font table (an earlier run left it, or
// kept it on purpose) is adopted with no font-table change. It reports
// whether it changed the table.
func (m *Manager) loadLocked(p string, ids []int64, failed *[]FontError) bool {
	if m.leftovers {
		if loaded, err := m.gdi.IsLoaded(p); err == nil && loaded {
			m.loaded[p] = true
			return false
		}
	}
	if _, err := m.gdi.AddFontResource(p); err != nil {
		if errors.Is(err, winfont.ErrUnsupportedPlatform) {
			return false // non-Windows dev build: intent only
		}
		m.log.Warn("activation: load failed", "path", p, "err", err)
		for _, id := range ids {
			*failed = append(*failed, FontError{FontID: id, Path: p, Err: err.Error()})
		}
		return true // a failed load still costs a throttled call
	}
	// With leftovers possible (and no probe answer) this add may have
	// stacked on an earlier run's reference, so unloading drains it.
	m.loaded[p] = m.leftovers
	m.unbroadcast = true
	return true
}

// unloadLocked removes p's references (see loaded) and stops holding it.
func (m *Manager) unloadLocked(p string) {
	removed := 0
	if m.loaded[p] {
		removed = m.drainLocked(p)
	} else if err := m.gdi.RemoveFontResource(p); err == nil {
		removed = 1
	} else if errors.Is(err, winfont.ErrUnsupportedPlatform) {
		removed = 1 // nothing was loaded on this platform
	}
	if removed == 0 {
		// Keep going: Windows may already have dropped it (file
		// deleted); holding the entry would retry forever.
		m.log.Warn("activation: unload found nothing to remove", "path", p)
	}
	delete(m.loaded, p)
	m.unbroadcast = true
}

// adoptLoaded holds every wanted file that is already in the session's
// font table, at ~0.2 ms each and no font-table change, so that after a
// crash or a kept-fonts quit they are all accounted for before the slow
// loads of the rest begin (and a quit meanwhile unloads them).
func (m *Manager) adoptLoaded(ctx context.Context) error {
	want, err := m.store.ListLoadableActivePaths(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(want))
	var paths []string
	for _, p := range want {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for lo := 0; lo < len(paths); lo += batchSize {
		if err := m.adoptBatch(ctx, paths[lo:min(lo+batchSize, len(paths))]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) adoptBatch(ctx context.Context, batch []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	want, err := m.store.ListLoadableActiveByPath(ctx, batch)
	if err != nil {
		return err
	}
	for _, p := range batch {
		if _, wanted := want[p]; !wanted {
			continue
		}
		if _, held := m.loaded[p]; held {
			continue
		}
		if loaded, err := m.gdi.IsLoaded(p); err == nil && loaded {
			m.loaded[p] = true
		}
	}
	return nil
}

// drainLocked removes every reference to p that GDI holds and returns
// how many there were.
func (m *Manager) drainLocked(p string) int {
	n := 0
	for n < maxRefs && m.gdi.RemoveFontResource(p) == nil {
		n++
	}
	return n
}

func (m *Manager) flushBroadcast() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.unbroadcast {
		return nil
	}
	if err := m.broadcastLocked(); err != nil {
		return fmt.Errorf("broadcast: %w", err)
	}
	return nil
}

func (m *Manager) broadcastLocked() error {
	m.unbroadcast = false
	m.lastBroadcast = time.Now()
	if err := m.gdi.BroadcastFontChange(); err != nil && !errors.Is(err, winfont.ErrUnsupportedPlatform) {
		return err
	}
	return nil
}

// Restore loads every font that was active when the app last closed
// (spec "RestoreOnLaunch"). It is meant to run in the background while
// the UI is already up: it reports progress through report (called
// without the lock held), and stops when ctx is cancelled or the manager
// is closed.
//
// Files still loaded in the session (left by a killed run, or kept
// loaded at the last quit) are adopted at no cost. If the last run did
// not exit cleanly, or kept its fonts, Restore then checks every library
// file for fonts that nothing wants any more and unloads them.
func (m *Manager) Restore(ctx context.Context, report func(RestoreStatus)) ([]FontError, error) {
	if report == nil {
		report = func(RestoreStatus) {}
	}
	m.setStatus(RestoreStatus{Running: true}, report)
	defer func() {
		st := m.RestoreStatus()
		st.Running = false
		m.setStatus(st, report)
	}()
	m.mu.Lock()
	m.sweepPending = true // nothing is known until the marker is read
	m.mu.Unlock()

	// Font work is held until the gate passes and the marker is read, so
	// every load knows whether leftovers are possible. However Restore
	// ends, it must not stay held.
	defer m.openReady()
	if m.gate != nil {
		if err := m.gate(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// Better to carry on than to hold every toggle forever.
			m.log.Warn("activation: waiting for an earlier instance", "err", err)
		}
	}

	prev, havePrev, err := m.readMarker(ctx)
	if err != nil {
		m.log.Warn("activation: read session marker", "err", err)
	}
	// No marker: an older build or a first run; assume the worst.
	sweep := !havePrev || !prev.Clean || prev.Kept

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	m.sweepPending = sweep
	m.leftovers = sweep
	dirty := sessionMarker{Session: m.session(), Clean: false}
	werr := m.writeMarker(ctx, dirty)
	if werr != nil {
		werr = m.writeMarker(ctx, dirty) // one retry (e.g. SQLITE_BUSY)
	}
	if werr != nil {
		m.log.Warn("activation: write session marker", "err", werr)
	} else {
		m.armed = true
	}
	m.mu.Unlock()
	m.openReady()

	if sweep {
		if err := m.adoptLoaded(ctx); err != nil {
			return nil, err
		}
	}
	failed, err := m.Reconcile(WithProgress(ctx, func(done, total int) {
		m.setStatus(RestoreStatus{Running: true, Done: done, Total: total}, report)
	}))
	if err != nil || !sweep {
		return failed, err
	}
	n, err := m.SweepStale(ctx)
	if err != nil {
		return failed, err
	}
	if n > 0 {
		m.log.Info("activation: unloaded fonts left by an earlier run", "count", n)
	}
	m.mu.Lock()
	m.sweepPending = false
	m.mu.Unlock()
	return failed, nil
}

// RestoreStatus returns the launch restore's progress. It never waits
// on font loading.
func (m *Manager) RestoreStatus() RestoreStatus {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	return m.status
}

func (m *Manager) setStatus(st RestoreStatus, report func(RestoreStatus)) {
	m.statusMu.Lock()
	m.status = st
	m.statusMu.Unlock()
	report(st)
}

func (m *Manager) readMarker(ctx context.Context) (sessionMarker, bool, error) {
	v, ok, err := m.store.GetPreference(ctx, sessionKey)
	if err != nil || !ok {
		return sessionMarker{}, false, err
	}
	var mk sessionMarker
	if err := json.Unmarshal([]byte(v), &mk); err != nil {
		return sessionMarker{}, false, nil // unreadable: treat as missing
	}
	return mk, true, nil
}

func (m *Manager) writeMarker(ctx context.Context, mk sessionMarker) error {
	b, err := json.Marshal(mk)
	if err != nil {
		return err
	}
	return m.store.SetPreference(ctx, sessionKey, string(b))
}

// SweepStale unloads library fonts that Windows still has loaded but that
// nothing wants: leftovers from earlier runs that were killed before they
// could unload, or from older builds. The manager only tracks what it
// holds, so without this they stay in the session (and in other apps'
// font lists) until the user logs off. Returns how many font files were
// unloaded. Checking a file is cheap and done without the lock; only the
// unloads take it. It returns an error if it stopped before checking
// every file.
func (m *Manager) SweepStale(ctx context.Context) (int, error) {
	if err := m.waitReady(ctx); err != nil {
		return 0, err
	}
	paths, err := m.store.ListLibraryPaths(ctx)
	if err != nil {
		return 0, err
	}
	want, err := m.store.ListLoadableActivePaths(ctx)
	if err != nil {
		return 0, err
	}
	wanted := make(map[string]struct{}, len(want))
	for _, p := range want {
		wanted[p] = struct{}{}
	}
	swept := 0
	for _, p := range paths {
		if _, ok := wanted[p]; ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return swept, errors.Join(err, m.flushBroadcast())
		}
		// Without the probe, fall through and try to remove.
		if loaded, err := m.gdi.IsLoaded(p); err == nil && !loaded {
			continue
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return swept, ErrClosed
		}
		// A path held meanwhile (the user switched it on) is ours.
		if _, held := m.loaded[p]; !held && m.drainLocked(p) > 0 {
			swept++
			m.unbroadcast = true
		}
		m.mu.Unlock()
	}
	return swept, m.flushBroadcast()
}

// Rebroadcast re-sends WM_FONTCHANGE without changing anything. Useful
// when an application missed the original broadcast.
func (m *Manager) Rebroadcast() error {
	return m.gdi.BroadcastFontChange()
}

// UnloadAll removes every font this process holds and broadcasts once.
// Intent in the store is untouched, so the next launch restores them.
// After it returns the manager is closed: later operations return
// ErrClosed and nothing more is loaded. Safe to call more than once.
// Each file costs a throttled ~200 ms font-table change, so call it
// after the window is gone.
//
// Fonts added with AddFontResourceEx and dwFlags=0 are not private to
// the process: Windows keeps them until logoff unless they are removed.
// Call this on shutdown so "quit" really means "deactivate"; Detach is
// the alternative that leaves them loaded.
func (m *Manager) UnloadAll() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeLocked()
	var errs []error
	for path := range m.loaded {
		m.unloadLocked(path)
	}
	if m.unbroadcast {
		if err := m.broadcastLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	// Record a clean exit only when nothing can be left behind: the
	// next launch then skips the sweep entirely.
	if m.armed && !m.sweepPending {
		if err := m.writeMarker(context.Background(), sessionMarker{Session: m.session(), Clean: true}); err != nil {
			errs = append(errs, fmt.Errorf("write session marker: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Detach closes the manager but leaves every font it holds loaded, so
// quitting is instant and the next launch in this logon session adopts
// them instead of loading each again (~200 ms apiece). The fonts stay
// visible to other apps after quit, until logoff or the next launch
// unloads any that are no longer wanted.
func (m *Manager) Detach() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeLocked()
	// Fonts held but no longer wanted (their folder was just removed or
	// disabled, and the reconcile had not got to them) are unloaded now:
	// once their rows are gone no later sweep could find them.
	held := make([]string, 0, len(m.loaded))
	for p := range m.loaded {
		held = append(held, p)
	}
	for lo := 0; lo < len(held); lo += batchSize {
		batch := held[lo:min(lo+batchSize, len(held))]
		want, err := m.store.ListLoadableActiveByPath(context.Background(), batch)
		if err != nil {
			m.log.Warn("activation: check held fonts at quit", "err", err)
			break
		}
		for _, p := range batch {
			if _, ok := want[p]; !ok {
				m.unloadLocked(p)
			}
		}
	}
	if m.unbroadcast {
		if err := m.broadcastLocked(); err != nil {
			return err
		}
	}
	if m.armed && !m.sweepPending {
		return m.writeMarker(context.Background(), sessionMarker{Session: m.session(), Clean: true, Kept: true})
	}
	return nil
}

func (m *Manager) closeLocked() {
	if !m.closed {
		m.closed = true
		close(m.done)
	}
}

// eligible splits ids into those the manager may activate (library
// fonts with an available file) and rejections with a reason.
func (m *Manager) eligible(ctx context.Context, ids []int64) ([]int64, []FontError, error) {
	ids = dedupe(ids)
	cands, err := m.store.ListActivationCandidates(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var ok []int64
	var rejected []FontError
	for _, id := range ids {
		f, found := cands[id]
		switch {
		case !found:
			rejected = append(rejected, FontError{FontID: id, Err: "font not found"})
		case f.Format == "woff" || f.Format == "woff2":
			rejected = append(rejected, FontError{FontID: id, Path: f.Path, Err: "web fonts cannot be activated on Windows"})
		case f.Source != store.FontSourceLibrary:
			rejected = append(rejected, FontError{FontID: id, Path: f.Path, Err: "system fonts cannot be toggled"})
		case !f.Available:
			rejected = append(rejected, FontError{FontID: id, Path: f.Path, Err: "font file is missing"})
		default:
			ok = append(ok, id)
		}
	}
	return ok, rejected, nil
}

func sortFailed(failed []FontError) {
	sort.SliceStable(failed, func(i, j int) bool { return failed[i].FontID < failed[j].FontID })
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func dedupe(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func union(a, b []int64) []int64 { return dedupe(append(append([]int64{}, a...), b...)) }
