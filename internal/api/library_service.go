package api

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/amnuts/skrifttype/internal/activation"
	"github.com/amnuts/skrifttype/internal/library"
	"github.com/amnuts/skrifttype/internal/store"
	"github.com/amnuts/skrifttype/internal/winfont"
)

// Event names emitted to the frontend.
const (
	// EventLibraryScanning carries a bool: true when a rescan starts,
	// false when the last queued rescan finishes.
	EventLibraryScanning = "library:scanning"
	// EventLibraryChanged carries a ScanReportDTO after each rescan.
	EventLibraryChanged = "library:changed"
	// EventActivationProgress carries an ActivationProgressDTO while a bulk
	// on/off of many fonts runs.
	EventActivationProgress = "activation:progress"
	// EventActivationRestore carries a RestoreStatusDTO while the launch
	// restore re-loads the fonts that were active at the last quit.
	EventActivationRestore = "activation:restore"
)

// Emitter sends an event to the frontend. main wires it to
// app.Event.Emit; tests pass a recorder or nil.
type Emitter func(name string, data any)

// FontQueryDTO filters ListFonts. TS's `scope: 'all' | 'active' | number`
// is split into Scope ("all" | "system" | "active" | "collection") +
// CollectionID. "all" is the library fonts (those from watched folders);
// "system" is the fonts installed in the OS.
type FontQueryDTO struct {
	Search          string   `json:"search"`
	Classifications []string `json:"classifications"`
	Scope           string   `json:"scope"`
	CollectionID    int64    `json:"collectionId"`
	Sort            string   `json:"sort"` // "family" (default) | "styles"
}

// ScanReportDTO summarises a rescan.
type ScanReportDTO struct {
	Scanned int    `json:"scanned"`
	Skipped int    `json:"skipped"`
	Errored int    `json:"errored"`
	Missing int    `json:"missing"`
	Error   string `json:"error,omitempty"`
	// Changed is false when the rescan found nothing new, so the UI can
	// skip reloading.
	Changed bool `json:"changed"`
}

// LibraryService exposes the font catalogue and rescanning.
type LibraryService struct {
	store   *store.Store
	lib     *library.Library
	cat     *Catalog
	mgr     *activation.Manager
	sysEnum winfont.SystemFontEnumerator
	emit    Emitter
	log     *slog.Logger

	// ctx bounds background rescans; cancelled on shutdown.
	ctx context.Context

	mu      sync.Mutex
	running bool
	again   bool
	// dirty is set by Rescan: the caller knows something changed (a
	// folder was added, removed or toggled, a font installed), so the
	// next pass refreshes the catalogue and the loaded fonts whatever
	// the scan finds.
	dirty bool
	done  chan struct{} // closed when the current rescan loop exits

	// The reconcile after a rescan runs on its own coalesced loop: it can
	// take minutes of throttled font loads (e.g. a folder of active fonts
	// re-enabled, or while the launch restore is still loading), and the
	// scan's results and the next scan must not wait for it.
	recRunning bool
	recAgain   bool
	recDone    chan struct{} // closed when the current reconcile loop exits
}

// NewLibraryService wires the service. ctx should be cancelled on
// application shutdown so an in-flight scan stops promptly.
func NewLibraryService(ctx context.Context, st *store.Store, lib *library.Library, cat *Catalog,
	mgr *activation.Manager, sysEnum winfont.SystemFontEnumerator, emit Emitter, log *slog.Logger) *LibraryService {
	if emit == nil {
		emit = func(string, any) {}
	}
	if log == nil {
		log = slog.Default()
	}
	return &LibraryService{ctx: ctx, store: st, lib: lib, cat: cat, mgr: mgr, sysEnum: sysEnum, emit: emit, log: log}
}

// ListFonts returns the families matching q.
func (s *LibraryService) ListFonts(q FontQueryDTO) ([]FontDTO, error) {
	ctx := context.Background()
	idx, err := s.cat.index(ctx)
	if err != nil {
		return nil, err
	}

	var scope map[int64]struct{}
	var source string // restricts to library or system fonts when set
	switch q.Scope {
	case "all":
		source = store.FontSourceLibrary
	case "system":
		source = "system"
	case "active":
		ids, err := s.store.ListActiveFontIDs(ctx)
		if err != nil {
			return nil, err
		}
		scope = toSet(idx.familiesOf(ids))
	case "collection":
		ids, err := s.store.ListFontsInCollection(ctx, q.CollectionID)
		if err != nil {
			return nil, err
		}
		scope = toSet(idx.familiesOf(ids))
	}

	search := strings.ToLower(strings.TrimSpace(q.Search))
	out := make([]FontDTO, 0, len(idx.families))
	for _, fam := range idx.families {
		d := fam.dto
		if source != "" && (d.Source == store.FontSourceLibrary) != (source == store.FontSourceLibrary) {
			continue
		}
		if scope != nil {
			if _, ok := scope[d.ID]; !ok {
				continue
			}
		}
		if len(q.Classifications) > 0 && (d.Classification == nil || !slices.Contains(q.Classifications, *d.Classification)) {
			continue
		}
		if search != "" && !matches(d, search) {
			continue
		}
		out = append(out, d)
	}
	if q.Sort == "styles" {
		slices.SortStableFunc(out, func(a, b FontDTO) int { return cmp.Compare(b.StyleCount, a.StyleCount) })
	}
	return out, nil
}

// ScopeCountsDTO is the number of families in the two library-wide scopes.
type ScopeCountsDTO struct {
	System    int `json:"system"`
	Available int `json:"available"`
	// Activatable is how many Available families can be switched on: those
	// with at least one present, non-web-font face.
	Activatable int `json:"activatable"`
}

// ScopeCounts returns how many families the System and Available scopes hold,
// ignoring any search or classification filter.
func (s *LibraryService) ScopeCounts() (ScopeCountsDTO, error) {
	idx, err := s.cat.index(context.Background())
	if err != nil {
		return ScopeCountsDTO{}, err
	}
	var c ScopeCountsDTO
	for _, fam := range idx.families {
		if fam.dto.Source == store.FontSourceLibrary {
			c.Available++
			if slices.ContainsFunc(fam.dto.Styles, func(st FontStyleDTO) bool { return st.Activatable && st.Available }) {
				c.Activatable++
			}
		} else {
			c.System++
		}
	}
	return c, nil
}

func matches(d FontDTO, q string) bool {
	if strings.Contains(strings.ToLower(d.Family), q) {
		return true
	}
	for _, p := range []*string{d.Designer, d.Foundry} {
		if p != nil && strings.Contains(strings.ToLower(*p), q) {
			return true
		}
	}
	return false
}

// GetFont returns one family, or null if the ID is unknown.
func (s *LibraryService) GetFont(id int64) (*FontDTO, error) {
	idx, err := s.cat.index(context.Background())
	if err != nil {
		return nil, err
	}
	fam, ok := idx.byID[id]
	if !ok {
		return nil, nil
	}
	d := fam.dto
	return &d, nil
}

// GetGlyphRanges returns the family's merged cmap coverage.
func (s *LibraryService) GetGlyphRanges(id int64) ([]RangeDTO, error) {
	idx, err := s.cat.index(context.Background())
	if err != nil {
		return nil, err
	}
	fam, ok := idx.byID[id]
	if !ok {
		return []RangeDTO{}, nil
	}
	ranges, err := s.cat.rangesOf(context.Background(), fam)
	if err != nil {
		return nil, err
	}
	out := make([]RangeDTO, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, RangeDTO{Start: r.Lo, End: r.Hi})
	}
	return out, nil
}

// IsScanning reports whether a rescan is in progress.
func (s *LibraryService) IsScanning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Rescan queues a rescan of every enabled folder and the system fonts
// and returns immediately. Requests made while a scan is running are
// coalesced into one follow-up scan. Progress arrives as
// library:scanning / library:changed events. The catalogue and loaded
// fonts are refreshed afterwards even if the scan finds nothing new.
func (s *LibraryService) Rescan() { s.queue(true) }

// CatchUp is Rescan for picking up changes made while the app was closed:
// when the scan finds nothing new it leaves the catalogue and the loaded
// fonts alone, and reports changed=false. (A function rather than a
// method so it is not bound to the frontend.)
func CatchUp(s *LibraryService) { s.queue(false) }

func (s *LibraryService) queue(dirty bool) {
	s.mu.Lock()
	s.dirty = s.dirty || dirty
	if s.running {
		s.again = true
		s.mu.Unlock()
		return
	}
	s.running = true
	s.done = make(chan struct{})
	done := s.done
	s.mu.Unlock()

	s.emit(EventLibraryScanning, true)
	go func() {
		defer close(done)
		for {
			s.mu.Lock()
			force := s.dirty
			s.dirty = false
			s.mu.Unlock()
			s.emit(EventLibraryChanged, s.rescanOnce(s.ctx, force))
			// Files may have appeared, vanished, or had their folder
			// disabled. When nothing changed this is one query and no
			// font-table work, unless an earlier load failed, which it
			// retries.
			s.reconcileSoon()
			s.mu.Lock()
			if !s.again || s.ctx.Err() != nil {
				s.running = false
				s.mu.Unlock()
				s.emit(EventLibraryScanning, false)
				return
			}
			s.again = false
			s.mu.Unlock()
		}
	}()
}

// WaitRescans blocks until any in-flight rescan and the reconcile it
// started have finished, or until timeout. For orderly shutdown; reports
// whether they finished.
func WaitRescans(s *LibraryService, timeout time.Duration) bool {
	finished := make(chan struct{})
	go func() { s.wait(); close(finished) }()
	select {
	case <-finished:
		return true
	case <-time.After(timeout):
		return false
	}
}

// wait blocks until any in-flight rescan loop, and then any reconcile
// loop (which a rescan starts), has finished.
func (s *LibraryService) wait() {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	s.mu.Lock()
	rec := s.recDone
	s.mu.Unlock()
	if rec != nil {
		<-rec
	}
}

func (s *LibraryService) rescanOnce(ctx context.Context, force bool) ScanReportDTO {
	var system []library.SystemFontFile
	if s.sysEnum != nil {
		fonts, err := s.sysEnum.EnumerateSystemFonts()
		switch {
		case errors.Is(err, winfont.ErrUnsupportedPlatform):
			// Leave any existing system rows alone.
		case err != nil:
			s.log.Warn("library: enumerate system fonts", "err", err)
		default:
			system = make([]library.SystemFontFile, 0, len(fonts))
			for _, f := range fonts {
				system = append(system, library.SystemFontFile{Path: f.FilePath, Source: string(f.Source)})
			}
		}
	}

	rep, err := s.lib.Rescan(ctx, system)
	dto := ScanReportDTO{Scanned: rep.Scanned, Skipped: rep.Skipped, Errored: rep.Errored, Missing: rep.Missing}
	if err != nil {
		s.log.Warn("library: rescan", "err", err)
		dto.Error = err.Error()
	}
	// A failed scan may have changed some rows before it stopped.
	dto.Changed = force || err != nil || rep.Scanned+rep.Errored+rep.Missing > 0
	if dto.Changed {
		// Build the new catalogue here, before library:changed goes out,
		// so the UI's reload finds it ready; until then readers keep the
		// old one instead of waiting on the build.
		if err := s.cat.Refresh(ctx); err != nil {
			s.cat.Invalidate() // the next read rebuilds
			if ctx.Err() == nil {
				s.log.Warn("library: rebuild catalogue", "err", err)
			}
		}
	}
	return dto
}

// reconcileSoon brings the loaded fonts in line with the store in the
// background; requests made while one runs are coalesced into one more.
func (s *LibraryService) reconcileSoon() {
	s.mu.Lock()
	if s.recRunning {
		s.recAgain = true
		s.mu.Unlock()
		return
	}
	s.recRunning = true
	s.recDone = make(chan struct{})
	done := s.recDone
	s.mu.Unlock()
	go func() {
		defer close(done)
		for {
			if _, err := s.mgr.Reconcile(s.ctx); err != nil && !errors.Is(err, activation.ErrClosed) && s.ctx.Err() == nil {
				s.log.Warn("library: reconcile after rescan", "err", err)
			}
			s.mu.Lock()
			if !s.recAgain || s.ctx.Err() != nil {
				s.recRunning = false
				s.mu.Unlock()
				return
			}
			s.recAgain = false
			s.mu.Unlock()
		}
	}()
}

func toSet(ids []int64) map[int64]struct{} {
	out := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}
