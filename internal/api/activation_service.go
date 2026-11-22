package api

import (
	"context"
	"fmt"
	"slices"

	"github.com/amnuts/skrifttype/internal/activation"
	"github.com/amnuts/skrifttype/internal/store"
)

// FontErrorDTO reports a family that could not be activated.
type FontErrorDTO struct {
	FontID int64  `json:"fontId"`
	Error  string `json:"error"`
}

// ActivationDiffDTO mirrors ActivationDiff in TS, in family IDs.
type ActivationDiffDTO struct {
	Loaded   []int64        `json:"loaded"`
	Unloaded []int64        `json:"unloaded"`
	NoOp     []int64        `json:"noop"`
	Failed   []FontErrorDTO `json:"failed"`
}

// ActivationService exposes on-demand activation to the frontend.
// Every method takes and returns family IDs; the catalogue expands
// them to faces for the activation manager.
type ActivationService struct {
	store *store.Store
	cat   *Catalog
	mgr   *activation.Manager
	emit  Emitter
}

// ActivationProgressDTO reports how far a bulk activation has got.
type ActivationProgressDTO struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

// RestoreStatusDTO reports the launch restore, in font files.
type RestoreStatusDTO struct {
	Running bool `json:"running"`
	Done    int  `json:"done"`
	Total   int  `json:"total"`
}

func restoreDTO(st activation.RestoreStatus) RestoreStatusDTO {
	return RestoreStatusDTO{Running: st.Running, Done: st.Done, Total: st.Total}
}

// RestoreReporter returns the callback main passes to Manager.Restore: it
// forwards each status to the frontend as activation:restore.
func RestoreReporter(emit Emitter) func(activation.RestoreStatus) {
	if emit == nil {
		return nil
	}
	return func(st activation.RestoreStatus) { emit(EventActivationRestore, restoreDTO(st)) }
}

// RestoreStatus returns the launch restore's progress. Events sent before
// the frontend subscribed are lost, so it asks once on startup.
func (s *ActivationService) RestoreStatus() RestoreStatusDTO {
	return restoreDTO(s.mgr.RestoreStatus())
}

// NewActivationService wires the service.
func NewActivationService(st *store.Store, cat *Catalog, mgr *activation.Manager, emit Emitter) *ActivationService {
	if emit == nil {
		emit = func(string, any) {}
	}
	return &ActivationService{store: st, cat: cat, mgr: mgr, emit: emit}
}

// GetActiveSet returns, per active family, the source keys holding it
// active: "manual" and/or "collection:<id>".
func (s *ActivationService) GetActiveSet() (map[int64][]string, error) {
	ctx := context.Background()
	rows, err := s.store.ListActivations(ctx)
	if err != nil {
		return nil, err
	}
	idx, err := s.cat.index(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]string)
	for _, r := range rows {
		fam, ok := idx.faceFam[r.FontID]
		if !ok {
			continue
		}
		key := sourceKey(r.Source)
		if !slices.Contains(out[fam], key) {
			out[fam] = append(out[fam], key)
		}
	}
	return out, nil
}

func sourceKey(src store.ActivationSource) string {
	if src.Kind == store.ActivationKindCollection && src.SourceID.Valid {
		return fmt.Sprintf("collection:%d", src.SourceID.Int64)
	}
	return src.Kind
}

// ActivateManual activates every face of the family.
func (s *ActivationService) ActivateManual(id int64) (ActivationDiffDTO, error) {
	ctx := context.Background()
	faces, err := s.cat.FacesOf(ctx, id)
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	d, err := s.mgr.ActivateManual(ctx, faces...)
	return s.toDTO(ctx, d, err)
}

// DeactivateManual drops the manual source from every face of the
// family. Faces also held by an active collection stay loaded.
func (s *ActivationService) DeactivateManual(id int64) (ActivationDiffDTO, error) {
	ctx := context.Background()
	faces, err := s.cat.FacesOf(ctx, id)
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	d, err := s.mgr.DeactivateManual(ctx, faces...)
	return s.toDTO(ctx, d, err)
}

// Deactivate turns the family off whatever is holding it: the manual
// source and any active collection. Re-toggling the collection restores it.
func (s *ActivationService) Deactivate(id int64) (ActivationDiffDTO, error) {
	ctx := context.Background()
	faces, err := s.cat.FacesOf(ctx, id)
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	d, err := s.mgr.Deactivate(ctx, faces...)
	return s.toDTO(ctx, d, err)
}

// ActivateAllAvailable switches on every activatable font in the library
// (System fonts and web fonts are skipped).
func (s *ActivationService) ActivateAllAvailable() (ActivationDiffDTO, error) {
	ctx := context.Background()
	idx, err := s.cat.index(ctx)
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	var faces []int64
	for _, fam := range idx.families {
		for _, st := range fam.dto.Styles {
			if st.Activatable && st.Available {
				faces = append(faces, st.ID)
			}
		}
	}
	return s.bulk(ctx, faces, s.mgr.ActivateManual)
}

// DeactivateAll switches off every active font, whatever is holding it.
func (s *ActivationService) DeactivateAll() (ActivationDiffDTO, error) {
	ctx := context.Background()
	// Including fonts outside the catalogue (e.g. in a disabled folder):
	// they are switched off too.
	ids, err := s.store.ListActiveFontIDs(ctx)
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	return s.bulk(ctx, ids, s.mgr.Deactivate)
}

// bulk applies fn to every font as one operation: the intent is written
// in one transaction, then the fonts are loaded or unloaded in batches
// while activation:progress reports how many font files are done.
func (s *ActivationService) bulk(ctx context.Context, ids []int64,
	fn func(context.Context, ...int64) (activation.Diff, error)) (ActivationDiffDTO, error) {
	s.emit(EventActivationProgress, ActivationProgressDTO{Done: 0, Total: 0})
	d, err := fn(activation.WithProgress(ctx, func(done, total int) {
		s.emit(EventActivationProgress, ActivationProgressDTO{Done: done, Total: total})
	}), ids...)
	return s.toDTO(ctx, d, err)
}

// ActivateCollection switches a collection on.
func (s *ActivationService) ActivateCollection(id int64) (ActivationDiffDTO, error) {
	ctx := context.Background()
	d, err := s.mgr.ActivateCollection(ctx, id)
	return s.toDTO(ctx, d, err)
}

// DeactivateCollection switches a collection off.
func (s *ActivationService) DeactivateCollection(id int64) (ActivationDiffDTO, error) {
	ctx := context.Background()
	d, err := s.mgr.DeactivateCollection(ctx, id)
	return s.toDTO(ctx, d, err)
}

// Rebroadcast re-sends WM_FONTCHANGE for apps that missed it.
func (s *ActivationService) Rebroadcast() error { return s.mgr.Rebroadcast() }

func (s *ActivationService) toDTO(ctx context.Context, d activation.Diff, err error) (ActivationDiffDTO, error) {
	if err != nil {
		return ActivationDiffDTO{}, err
	}
	idx, ierr := s.cat.index(ctx)
	if ierr != nil {
		return ActivationDiffDTO{}, ierr
	}
	out := ActivationDiffDTO{
		Loaded:   idx.familiesOf(d.Loaded),
		Unloaded: idx.familiesOf(d.Unloaded),
		NoOp:     idx.familiesOf(d.NoOp),
		Failed:   []FontErrorDTO{},
	}
	seen := map[int64]bool{}
	for _, f := range d.Failed {
		fam, ok := idx.faceFam[f.FontID]
		if !ok || seen[fam] {
			continue
		}
		seen[fam] = true
		out.Failed = append(out.Failed, FontErrorDTO{FontID: fam, Error: f.Err})
	}
	return out, nil
}

// PrefKeepFontsOnQuit is the preference key ("true" / "false") for
// leaving active fonts loaded when the app quits, so that quitting and
// the next launch are instant instead of unloading and reloading each
// font file (~200 ms apiece in Windows). Unset means on; only "false"
// turns it off.
const PrefKeepFontsOnQuit = "activation.keepFontsOnQuit"
