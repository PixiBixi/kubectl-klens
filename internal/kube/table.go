package kube

import (
	"cmp"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Table buffers columnar rows and renders them aligned on visible width (ANSI
// escape codes are ignored when measuring), optionally sorted by a named
// column. Headers are bolded when the painter is enabled.
type Table struct {
	out       io.Writer
	painter   Painter
	headers   []string
	rows      [][]string
	sortCol   string
	sortKeys  map[string]func(string) float64
	filterCol []string
	names     []string
	hideCol   string
	hide      func(cell string) bool
	hideNote  string
	arena     []string
	multiline bool
}

// NewTable starts a table with the given painter and header row.
func NewTable(out io.Writer, p Painter, headers ...string) *Table {
	return &Table{out: out, painter: p, headers: headers}
}

// rowArena is how many cells each backing block holds: rows are slices of a
// shared block, not one allocation each. The three-index slice in Row keeps an
// append on one row from scribbling on the next.
const rowArena = 4096

// Multiline lets newlines and tabs through in cells, for a table whose values
// are meant to be read whole (decoded secrets).
func (t *Table) Multiline() { t.multiline = true }

// Row appends one data row, copying cols so the caller keeps ownership of it.
// Control characters are escaped: cells carry strings any tenant can set.
func (t *Table) Row(cols ...string) {
	if len(t.arena) < len(cols) {
		t.arena = make([]string, max(rowArena, len(cols)))
	}
	row := t.arena[:len(cols):len(cols)]
	t.arena = t.arena[len(cols):]
	for i, c := range cols {
		row[i] = t.painter.sanitize(c, t.multiline)
	}
	t.rows = append(t.rows, row)
}

// SortBy sorts rows ascending by the named column (case-insensitive match
// against the headers), detecting numeric columns so counts order naturally.
// An empty column name or one absent from the headers is a no-op.
func (t *Table) SortBy(column string) {
	t.sortCol = column
}

// FilterBy keeps only the rows where one of the named columns (matched like
// SortBy) matches one of names (see MatchesAny). Applied at Flush; no names, or
// no such column, keeps every row.
func (t *Table) FilterBy(columns, names []string) {
	t.filterCol, t.names = columns, names
}

// HideRows drops the rows whose column cell matches hide, after FilterBy, and
// writes a muted "N rows hidden <note>" line under the table so the drop is
// never silent. Applied at Flush.
func (t *Table) HideRows(column string, hide func(cell string) bool, note string) {
	t.hideCol, t.hide, t.hideNote = column, hide, note
}

// SortRank registers a custom sort key for a column, overriding the default
// text/numeric ordering when the table is sorted by it. Rows are ordered by the
// returned key ascending. Used for severity columns (e.g. a VERDICT column)
// where alphabetical order is meaningless and the rows should read worst-first.
func (t *Table) SortRank(column string, key func(cell string) int) {
	t.sortKey(column, func(cell string) float64 { return float64(key(cell)) })
}

// SortQuantity orders columns holding Kubernetes quantities (250m, 1Gi) or byte
// sizes (12B, 1.5KiB) by value. A placeholder cell sorts first.
func (t *Table) SortQuantity(columns ...string) {
	for _, c := range columns {
		t.sortKey(c, quantityKey)
	}
}

// SortAge orders columns holding kubectl-style ages (10m, 3h20m, 2d) by
// duration. A placeholder cell sorts first.
func (t *Table) SortAge(columns ...string) {
	for _, c := range columns {
		t.sortKey(c, ageKey)
	}
}

func (t *Table) sortKey(column string, key func(string) float64) {
	if t.sortKeys == nil {
		t.sortKeys = map[string]func(string) float64{}
	}
	t.sortKeys[strings.ToLower(column)] = key
}

// noValue is the sort key of a cell that holds no value: before every real one.
var noValue = math.Inf(-1)

func quantityKey(cell string) float64 {
	q, err := resource.ParseQuantity(strings.TrimSuffix(cell, "B"))
	if err != nil {
		return noValue
	}
	return q.AsApproximateFloat64()
}

// ageUnits are the units of duration.HumanDuration, in seconds.
var ageUnits = map[byte]float64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400, 'y': 365 * 86400}

func ageKey(cell string) float64 {
	total, start := 0.0, 0
	for i := range len(cell) {
		if cell[i] >= '0' && cell[i] <= '9' {
			continue
		}
		n, err := strconv.Atoi(cell[start:i])
		unit, ok := ageUnits[cell[i]]
		if err != nil || !ok {
			return noValue
		}
		total += float64(n) * unit
		start = i + 1
	}
	if start == 0 || start != len(cell) {
		return noValue
	}
	return total
}

const tableGap = 2

// maxCellWidth caps a cell that every other row would be padded to: one huge
// value anyone can write must not multiply the output by the row count.
const maxCellWidth = 300

const ellipsis = "..."

// truncate cuts c to maxCellWidth visible columns, ellipsis included. Color
// codes past the cut are kept, so a painted cell still ends with its reset.
func truncate(c string) string {
	if len(c) <= maxCellWidth || visibleWidth(c) <= maxCellWidth {
		return c
	}
	var b strings.Builder
	room := maxCellWidth - len(ellipsis)
	for c != "" {
		loc := ansiSeq.FindStringIndex(c)
		if loc == nil {
			loc = []int{len(c), len(c)}
		}
		if text := c[:loc[0]]; room >= 0 {
			if n := utf8.RuneCountInString(text); n <= room {
				b.WriteString(text)
				room -= n
			} else {
				b.WriteString(string([]rune(text)[:room]))
				b.WriteString(ellipsis)
				room = -1
			}
		}
		b.WriteString(c[loc[0]:loc[1]])
		c = c[loc[1]:]
	}
	return b.String()
}

// Flush renders the table, applying the sort column if one was set. Columns are
// padded to their widest visible cell plus a fixed gap; the last column is not
// padded (no trailing whitespace). Other cells are cut at maxCellWidth, after the
// sort and filters read them, unless the row is alone: nothing is padded to it,
// and "certs <name>" relies on it to print every name.
func (t *Table) Flush() error {
	t.filterRows()
	hidden := t.hideRows()
	if idx := t.columnIndex(t.sortCol); idx >= 0 {
		t.sortRows(idx)
	}
	widths := make([]int, len(t.headers))
	bytes := 0
	for i, h := range t.headers {
		widths[i] = visibleWidth(h)
		bytes += len(h)
	}
	for _, r := range t.rows {
		for i := range min(len(widths), len(r)) {
			if i < len(widths)-1 && len(t.rows) > 1 {
				r[i] = truncate(r[i])
			}
			bytes += len(r[i])
			widths[i] = max(widths[i], visibleWidth(r[i]))
		}
	}
	var b strings.Builder
	b.Grow(bytes + (len(t.rows)+1)*(maxPadding(widths)+1))
	t.writeLine(&b, widths, t.headers, true)
	for _, r := range t.rows {
		t.writeLine(&b, widths, r, false)
	}
	if hidden > 0 {
		noun := " rows hidden "
		if hidden == 1 {
			noun = " row hidden "
		}
		b.WriteString(t.painter.Escape(t.painter.Muted(strconv.Itoa(hidden) + noun + t.hideNote)))
		b.WriteByte('\n')
	}
	_, err := io.WriteString(t.out, b.String())
	return err
}

// filterRows drops the rows FilterBy excludes, in place.
func (t *Table) filterRows() {
	if len(t.names) == 0 {
		return
	}
	var idx []int
	for _, c := range t.filterCol {
		if i := t.columnIndex(c); i >= 0 {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return
	}
	t.rows = slices.DeleteFunc(t.rows, func(r []string) bool {
		for _, i := range idx {
			if MatchesAny(t.names, stripANSI(cell(r, i))) {
				return false
			}
		}
		return true
	})
}

// hideRows drops the rows HideRows excludes, in place, and returns how many.
func (t *Table) hideRows() int {
	idx := t.columnIndex(t.hideCol)
	if t.hide == nil || idx < 0 {
		return 0
	}
	n := len(t.rows)
	t.rows = slices.DeleteFunc(t.rows, func(r []string) bool { return t.hide(stripANSI(cell(r, idx))) })
	return n - len(t.rows)
}

// MatchesAny reports whether one of patterns, each a name or a glob, matches s
// or its last "/" segment ("web" finds "Deployment/web"). Unlike path.Match, a
// "*" crosses "/". A malformed pattern matches nothing.
func MatchesAny(patterns []string, s string) bool {
	base := s[strings.LastIndexByte(s, '/')+1:]
	s = flattenPath(s)
	for _, p := range patterns {
		p = flattenPath(p)
		if ok, _ := path.Match(p, s); ok {
			return true
		}
		if ok, _ := path.Match(p, base); ok {
			return true
		}
	}
	return false
}

// flattenPath hides "/" from path.Match, which treats it as a separator.
func flattenPath(s string) string { return strings.ReplaceAll(s, "/", "\x00") }

// maxPadding bounds the whitespace one line can need, so Flush sizes its Builder
// in one Grow. Overshooting is the point: doubling was the largest allocator.
func maxPadding(widths []int) int {
	total := 0
	for _, w := range widths[:max(0, len(widths)-1)] {
		total += w + tableGap
	}
	return total
}

// writeLine renders one row, padding each column (except the last) to its width
// based on visible content, so embedded ANSI codes don't shift columns.
func (t *Table) writeLine(b *strings.Builder, widths []int, cells []string, header bool) {
	last := len(t.headers) - 1
	for i := range t.headers {
		c := cell(cells, i)
		if header {
			c = t.painter.Escape(t.painter.Header(c))
		}
		b.WriteString(c)
		if i < last {
			b.WriteString(strings.Repeat(" ", widths[i]-visibleWidth(c)+tableGap))
		}
	}
	b.WriteByte('\n')
}

// sortRows orders rows ascending by column idx: a registered key if the column
// has one, else by numeric value when every cell is a number or a placeholder,
// else lexically. Keys are extracted once per row, not in the comparator.
func (t *Table) sortRows(idx int) {
	keys := make([]sortKey, len(t.rows))
	for i, r := range t.rows {
		keys[i] = sortKey{row: r, text: stripANSI(cell(r, idx))}
	}
	byKey := func(a, b sortKey) int { return cmp.Compare(a.text, b.text) }
	if key := t.sortKeys[strings.ToLower(t.sortCol)]; key != nil {
		for i := range keys {
			keys[i].num = key(keys[i].text)
		}
		byKey = byNum
	} else if parseNumeric(keys) {
		byKey = byNum
	}
	slices.SortStableFunc(keys, byKey)
	for i := range keys {
		t.rows[i] = keys[i].row
	}
}

// sortKey is a row paired with its extracted sort key.
type sortKey struct {
	row  []string
	text string
	num  float64
}

func byNum(a, b sortKey) int { return cmp.Compare(a.num, b.num) }

// parseNumeric fills in each key's num and reports whether the column is
// numeric: every cell a number or a placeholder, and at least one number.
func parseNumeric(keys []sortKey) bool {
	numeric := false
	for i := range keys {
		switch keys[i].text {
		case "-", "none", "<none>":
			keys[i].num = noValue
			continue
		}
		f, err := strconv.ParseFloat(keys[i].text, 64)
		if err != nil {
			return false
		}
		keys[i].num = f
		numeric = true
	}
	return numeric
}

func (t *Table) columnIndex(column string) int {
	if column == "" {
		return -1
	}
	return slices.IndexFunc(t.headers, func(h string) bool { return strings.EqualFold(h, column) })
}

func cell(row []string, idx int) string {
	if idx < len(row) {
		return row[idx]
	}
	return ""
}

// Label returns the value of the first of keys set and non-empty in labels, or
// a muted "<none>" when none is.
func Label(p Painter, labels map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return p.Muted("<none>")
}
