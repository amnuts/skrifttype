package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ActivationKind identifies the kind of source claiming a font is
// active. The values are stored in the activations.source_kind column.
type ActivationKind = string

const (
	// ActivationKindManual identifies a font activated directly by the
	// user (single-font toggle).
	ActivationKindManual ActivationKind = "manual"

	// ActivationKindCollection identifies a font activated as a member
	// of an active collection. The SourceID field of ActivationSource
	// holds the collection ID.
	ActivationKindCollection ActivationKind = "collection"
)

// ActivationSource is one (kind, source_id) tuple. For manual
// activations SourceID.Valid is false; for collection activations
// SourceID.Valid is true and Int64 is the collection ID.
type ActivationSource struct {
	Kind     ActivationKind
	SourceID sql.NullInt64
}

// ActivationDiff records the change in the *global* set of active
// fonts produced by a ReplaceActivationSet call. NewlyActive lists
// fonts that gained their first source; NewlyInactive lists fonts
// that lost their last source. Order is ascending font_id.
type ActivationDiff struct {
	NewlyActive   []int64
	NewlyInactive []int64
}

// AddActivationSource inserts one activation row. Returns true if this
// row brought the font from inactive to active (i.e., there was no
// other source). Re-adding an existing source is a no-op and returns
// false (no state change).
func (s *Store) AddActivationSource(ctx context.Context, fontID int64, src ActivationSource) (becameActive bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	wasActive, err := isActiveTx(ctx, tx, fontID)
	if err != nil {
		return false, fmt.Errorf("pre-check: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO activations (font_id, source_kind, source_id, activated_at)
		 VALUES (?, ?, ?, ?)`,
		fontID, src.Kind, src.SourceID, nowUnix(),
	); err != nil {
		return false, fmt.Errorf("insert activation: %w", err)
	}

	nowActive, err := isActiveTx(ctx, tx, fontID)
	if err != nil {
		return false, fmt.Errorf("post-check: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return !wasActive && nowActive, nil
}

// RemoveActivationSource deletes the matching row. Returns true if
// removing this row brought the font from active to inactive (i.e.,
// no other source remains). Removing a row that doesn't exist is a
// no-op and returns false.
func (s *Store) RemoveActivationSource(ctx context.Context, fontID int64, src ActivationSource) (becameInactive bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	wasActive, err := isActiveTx(ctx, tx, fontID)
	if err != nil {
		return false, fmt.Errorf("pre-check: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM activations
		 WHERE font_id = ? AND source_kind = ? AND source_id IS ?`,
		fontID, src.Kind, src.SourceID,
	); err != nil {
		return false, fmt.Errorf("delete activation: %w", err)
	}

	nowActive, err := isActiveTx(ctx, tx, fontID)
	if err != nil {
		return false, fmt.Errorf("post-check: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return wasActive && !nowActive, nil
}

// ReplaceActivationSet atomically replaces all activations rows
// matching (src.Kind, src.SourceID) with rows for the given fontIDs.
// Returns the diff in the GLOBAL active-font set as a result of this
// replacement.
//
// Use this for collection activate/deactivate (pass the collection's
// full member list to activate; pass nil to deactivate). For
// single-font manual toggles, use AddActivationSource /
// RemoveActivationSource directly.
//
// Only the rows that change are written, and the global diff is computed
// over the fonts the source held or now holds, so the cost is
// proportional to this source, not to the whole active set.
func (s *Store) ReplaceActivationSet(ctx context.Context, src ActivationSource, fontIDs []int64) (ActivationDiff, error) {
	return s.activationTx(ctx, func(tx *sql.Tx) (map[int64]struct{}, error) {
		held, err := fontIDsForSourceTx(ctx, tx, src)
		if err != nil {
			return nil, err
		}
		touched := make(map[int64]struct{}, len(held)+len(fontIDs))
		for _, id := range held {
			touched[id] = struct{}{}
		}
		for _, id := range fontIDs {
			touched[id] = struct{}{}
		}
		return touched, nil
	}, func(tx *sql.Tx) error {
		desired := idsJSON(fontIDs)
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM activations
			 WHERE source_kind = ? AND source_id IS ?
			   AND font_id NOT IN (SELECT value FROM json_each(?))`,
			src.Kind, src.SourceID, desired,
		); err != nil {
			return fmt.Errorf("clear source: %w", err)
		}
		return insertActivationsTx(ctx, tx, src, desired)
	})
}

// AddActivations gives each font the source (an existing row is kept)
// in one transaction and returns the change to the global active set.
func (s *Store) AddActivations(ctx context.Context, src ActivationSource, fontIDs []int64) (ActivationDiff, error) {
	return s.activationTx(ctx, touchedIDs(fontIDs), func(tx *sql.Tx) error {
		return insertActivationsTx(ctx, tx, src, idsJSON(fontIDs))
	})
}

// RemoveActivations drops the source from each font in one transaction
// and returns the change to the global active set.
func (s *Store) RemoveActivations(ctx context.Context, src ActivationSource, fontIDs []int64) (ActivationDiff, error) {
	return s.activationTx(ctx, touchedIDs(fontIDs), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM activations
			 WHERE source_kind = ? AND source_id IS ?
			   AND font_id IN (SELECT value FROM json_each(?))`,
			src.Kind, src.SourceID, idsJSON(fontIDs),
		); err != nil {
			return fmt.Errorf("remove activations: %w", err)
		}
		return nil
	})
}

// ClearActivations removes every activation source from each font in one
// transaction and returns the resulting change to the global active set.
func (s *Store) ClearActivations(ctx context.Context, fontIDs []int64) (ActivationDiff, error) {
	return s.activationTx(ctx, touchedIDs(fontIDs), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM activations WHERE font_id IN (SELECT value FROM json_each(?))`, idsJSON(fontIDs),
		); err != nil {
			return fmt.Errorf("clear activations: %w", err)
		}
		return nil
	})
}

// activationTx runs write in one transaction and returns how the global
// active set changed. Only fonts in the set returned by touched can
// change, so the before/after reads are limited to them.
func (s *Store) activationTx(ctx context.Context, touched func(*sql.Tx) (map[int64]struct{}, error), write func(*sql.Tx) error) (ActivationDiff, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ActivationDiff{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ids, err := touched(tx)
	if err != nil {
		return ActivationDiff{}, fmt.Errorf("touched: %w", err)
	}
	if len(ids) == 0 {
		return ActivationDiff{}, nil
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	scope := idsJSON(list)
	before, err := activeAmongTx(ctx, tx, scope)
	if err != nil {
		return ActivationDiff{}, fmt.Errorf("read before: %w", err)
	}
	if err := write(tx); err != nil {
		return ActivationDiff{}, err
	}
	after, err := activeAmongTx(ctx, tx, scope)
	if err != nil {
		return ActivationDiff{}, fmt.Errorf("read after: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ActivationDiff{}, fmt.Errorf("commit: %w", err)
	}
	return computeActivationDiff(before, after), nil
}

func touchedIDs(ids []int64) func(*sql.Tx) (map[int64]struct{}, error) {
	return func(*sql.Tx) (map[int64]struct{}, error) {
		out := make(map[int64]struct{}, len(ids))
		for _, id := range ids {
			out[id] = struct{}{}
		}
		return out, nil
	}
}

func insertActivationsTx(ctx context.Context, tx *sql.Tx, src ActivationSource, ids string) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO activations (font_id, source_kind, source_id, activated_at)
		 SELECT DISTINCT value, ?, ?, ? FROM json_each(?)`,
		src.Kind, src.SourceID, nowUnix(), ids,
	); err != nil {
		return fmt.Errorf("insert activations: %w", err)
	}
	return nil
}

// activeAmongTx returns which of the fonts in ids (a JSON array) have
// at least one activation row.
func activeAmongTx(ctx context.Context, tx *sql.Tx, ids string) (map[int64]struct{}, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT font_id FROM activations WHERE font_id IN (SELECT value FROM json_each(?))`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func fontIDsForSourceTx(ctx context.Context, tx *sql.Tx, src ActivationSource) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT font_id FROM activations WHERE source_kind = ? AND source_id IS ?`, src.Kind, src.SourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// idsJSON encodes ids as a JSON array for json_each, which lets one
// statement take any number of IDs.
func idsJSON(ids []int64) string {
	if len(ids) == 0 {
		return "[]"
	}
	b := make([]byte, 0, len(ids)*6+2)
	b = append(b, '[')
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, id, 10)
	}
	return string(append(b, ']'))
}

// ActivationCandidate is the part of a font row that decides whether it
// can be activated.
type ActivationCandidate struct {
	ID        int64
	Path      string
	Format    string
	Source    FontSource
	Available bool
}

// ListActivationCandidates returns the given fonts keyed by ID; unknown
// IDs are absent.
func (s *Store) ListActivationCandidates(ctx context.Context, ids []int64) (map[int64]ActivationCandidate, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT id, path, format, source, available FROM fonts WHERE id IN (SELECT value FROM json_each(?))`, idsJSON(ids))
	if err != nil {
		return nil, fmt.Errorf("list activation candidates: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]ActivationCandidate, len(ids))
	for rows.Next() {
		var c ActivationCandidate
		var avail int
		if err := rows.Scan(&c.ID, &c.Path, &c.Format, &c.Source, &avail); err != nil {
			return nil, err
		}
		c.Available = avail != 0
		out[c.ID] = c
	}
	return out, rows.Err()
}

// ListPathsOfFonts returns the distinct file paths of the given fonts,
// sorted.
func (s *Store) ListPathsOfFonts(ctx context.Context, ids []int64) ([]string, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT DISTINCT path FROM fonts WHERE id IN (SELECT value FROM json_each(?)) ORDER BY path`, idsJSON(ids))
	if err != nil {
		return nil, fmt.Errorf("list paths of fonts: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListLoadableActiveByPath is ListLoadableActivePaths restricted to the
// given paths: for each path that should be loaded it returns the active,
// loadable font IDs that use it. A path absent from the result should not
// be loaded.
//
// Paths are bound one parameter each (not passed as JSON), so a Windows
// file name that is not valid UTF-16 still matches byte for byte. Keep
// the slice small (the manager passes at most a batch).
func (s *Store) ListLoadableActiveByPath(ctx context.Context, paths []string) (map[string][]int64, error) {
	if len(paths) == 0 {
		return map[string][]int64{}, nil
	}
	args := make([]any, 0, len(paths)+1)
	for _, p := range paths {
		args = append(args, p)
	}
	args = append(args, FontSourceLibrary)
	rows, err := s.rdb.QueryContext(ctx, `
SELECT f.id, f.path
FROM fonts f
LEFT JOIN watched_roots w ON w.id = f.watched_root_id
WHERE f.path IN (?`+strings.Repeat(",?", len(paths)-1)+`)
  AND f.source = ? AND f.available = 1 AND f.format NOT IN ('woff', 'woff2') AND (w.id IS NULL OR w.enabled = 1)
  AND EXISTS (SELECT 1 FROM activations a WHERE a.font_id = f.id)
ORDER BY f.id`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list loadable active by path: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]int64)
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		out[path] = append(out[path], id)
	}
	return out, rows.Err()
}

// IsActive returns true if the font has at least one activation source.
func (s *Store) IsActive(ctx context.Context, fontID int64) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM activations WHERE font_id = ?`, fontID,
	).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("is active: %w", err)
	}
	return n > 0, nil
}

// ListActiveFontIDs returns the IDs of all currently-active fonts in
// ascending order.
func (s *Store) ListActiveFontIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT DISTINCT font_id FROM activations ORDER BY font_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list active: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListActivationSourcesForFont returns the activation sources currently
// keeping the font active, ordered by (kind, source_id).
func (s *Store) ListActivationSourcesForFont(ctx context.Context, fontID int64) ([]ActivationSource, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT source_kind, source_id FROM activations
		 WHERE font_id = ? ORDER BY source_kind, COALESCE(source_id, 0)`,
		fontID,
	)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()
	var out []ActivationSource
	for rows.Next() {
		var src ActivationSource
		if err := rows.Scan(&src.Kind, &src.SourceID); err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// isActiveTx is the within-transaction equivalent of IsActive.
func isActiveTx(ctx context.Context, tx *sql.Tx, fontID int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM activations WHERE font_id = ?`, fontID,
	).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// computeActivationDiff returns the symmetric difference of two
// distinct-font-id sets: NewlyActive = after \ before, NewlyInactive =
// before \ after. Output slices are sorted ascending.
func computeActivationDiff(before, after map[int64]struct{}) ActivationDiff {
	var diff ActivationDiff
	for id := range after {
		if _, ok := before[id]; !ok {
			diff.NewlyActive = append(diff.NewlyActive, id)
		}
	}
	for id := range before {
		if _, ok := after[id]; !ok {
			diff.NewlyInactive = append(diff.NewlyInactive, id)
		}
	}
	sort.Slice(diff.NewlyActive, func(i, j int) bool { return diff.NewlyActive[i] < diff.NewlyActive[j] })
	sort.Slice(diff.NewlyInactive, func(i, j int) bool { return diff.NewlyInactive[i] < diff.NewlyInactive[j] })
	return diff
}

// ActivationRow is one row of the activations table.
type ActivationRow struct {
	FontID int64
	Source ActivationSource
}

// ListActivations returns every activation row, ordered by font then
// source. Used to build the per-font source map the UI displays.
func (s *Store) ListActivations(ctx context.Context) ([]ActivationRow, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT font_id, source_kind, source_id FROM activations
		 ORDER BY font_id, source_kind, COALESCE(source_id, 0)`,
	)
	if err != nil {
		return nil, fmt.Errorf("list activations: %w", err)
	}
	defer rows.Close()
	var out []ActivationRow
	for rows.Next() {
		var r ActivationRow
		if err := rows.Scan(&r.FontID, &r.Source.Kind, &r.Source.SourceID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListFontIDsForSource returns the fonts held active by exactly this
// source, in ascending order.
func (s *Store) ListFontIDsForSource(ctx context.Context, src ActivationSource) ([]int64, error) {
	rows, err := s.rdb.QueryContext(ctx,
		`SELECT font_id FROM activations
		 WHERE source_kind = ? AND source_id IS ?
		 ORDER BY font_id`,
		src.Kind, src.SourceID,
	)
	if err != nil {
		return nil, fmt.Errorf("list fonts for source: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListLibraryPaths returns every distinct file path of a library font,
// whether or not it is available or currently active.
func (s *Store) ListLibraryPaths(ctx context.Context) ([]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT DISTINCT path FROM fonts WHERE source = ? ORDER BY path`, FontSourceLibrary)
	if err != nil {
		return nil, fmt.Errorf("list library paths: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListLoadableActivePaths returns font_id -> path for every active font
// that the activation layer should actually have loaded: library fonts
// whose file is available and whose watched root (if any) is enabled.
// System fonts and missing files are excluded (spec §5 invariants 4/5), as
// are WOFF/WOFF2 web fonts, which GDI cannot load: this is the single
// source of paths for reconcile, so a stale activation row for a web font
// never reaches AddFontResource.
func (s *Store) ListLoadableActivePaths(ctx context.Context) (map[int64]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `
SELECT DISTINCT f.id, f.path
FROM activations a
JOIN fonts f ON f.id = a.font_id
LEFT JOIN watched_roots w ON w.id = f.watched_root_id
WHERE f.source = ? AND f.available = 1 AND f.format NOT IN ('woff', 'woff2') AND (w.id IS NULL OR w.enabled = 1)`,
		FontSourceLibrary,
	)
	if err != nil {
		return nil, fmt.Errorf("list loadable active paths: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		out[id] = path
	}
	return out, rows.Err()
}
