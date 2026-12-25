package kube

import (
	"bytes"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func rowsOf(t *testing.T, out string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected header + rows, got %q", out)
	}
	return lines[1:] // drop header
}

func TestTableSortByStringColumn(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{}), "NAME", "ZONE")
	tbl.Row("node-b", "europe-west9-c")
	tbl.Row("node-a", "europe-west9-a")
	tbl.SortBy("zone")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	if !strings.HasPrefix(rows[0], "node-a") {
		t.Fatalf("want europe-west9-a row first, got:\n%s", buf.String())
	}
}

func TestTableSortByNumericColumn(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{}), "NODE", "PODS")
	tbl.Row("a", "2")
	tbl.Row("b", "10")
	tbl.SortBy("pods")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	// Numeric, not lexical: 2 before 10.
	if !strings.HasPrefix(rows[0], "a") {
		t.Fatalf("want 2 before 10 (numeric), got:\n%s", buf.String())
	}
}

func TestTableSortByColoredNumericColumn(t *testing.T) {
	var buf bytes.Buffer
	paint := NewPainter(Flags{Color: true})
	tbl := NewTable(&buf, paint, "NODE", "FREE")
	tbl.Row("a", paint.Bad("2"))   // red
	tbl.Row("b", paint.OK("100"))  // green
	tbl.Row("c", paint.Warn("23")) // yellow
	tbl.SortBy("free")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	// ANSI codes must be stripped before comparing: numeric order 2 < 23 < 100,
	// not sorted by the color-code prefix (which would put red 2 then green 100).
	for i, want := range []string{"a", "c", "b"} {
		if !strings.HasPrefix(rows[i], want) {
			t.Fatalf("want numeric order a(2),c(23),b(100), got:\n%s", buf.String())
		}
	}
}

func TestTableSortByRankOverridesText(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{}), "NAME", "VERDICT")
	tbl.Row("a", "OK")
	tbl.Row("b", "NO-LIVENESS")
	tbl.Row("c", "NO-PROBES")
	// Worst-first ranking, not alphabetical (which would put NO-LIVENESS first).
	rank := map[string]int{"NO-PROBES": 0, "NO-LIVENESS": 1, "OK": 2}
	tbl.SortRank("verdict", func(cell string) int { return rank[cell] })
	tbl.SortBy("verdict")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	for i, want := range []string{"c", "b", "a"} {
		if !strings.HasPrefix(rows[i], want) {
			t.Fatalf("want rank order c(NO-PROBES),b(NO-LIVENESS),a(OK), got:\n%s", buf.String())
		}
	}
}

func TestTableSortNoColumnKeepsOrder(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{}), "NAME")
	tbl.Row("z")
	tbl.Row("a")
	tbl.SortBy("")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	if rows[0] != "z" {
		t.Fatalf("want insertion order preserved, got:\n%s", buf.String())
	}
}

func TestTablePlainOutputUnchanged(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{}), "NAME", "STATUS", "AGE")
	tbl.Row("node-a", "Ready", "10d")
	tbl.Row("node-bbbb", "NotReady", "3d")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "NAME       STATUS    AGE\n" +
		"node-a     Ready     10d\n" +
		"node-bbbb  NotReady  3d\n"
	if buf.String() != want {
		t.Fatalf("plain table mismatch:\ngot:\n%q\nwant:\n%q", buf.String(), want)
	}
}

func TestTableColoredColumnStaysAligned(t *testing.T) {
	var buf bytes.Buffer
	paint := NewPainter(Flags{Color: true})
	tbl := NewTable(&buf, paint, "NAME", "STATUS", "AGE")
	tbl.Row("node-a", paint.OK("Ready"), "10d") // colored middle column
	tbl.Row("node-bbbb", paint.Bad("NotReady"), "3d")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	// Strip ANSI, then the de-colored output must equal the plain layout: the
	// AGE column lines up despite the color codes.
	plain := ansiSeq.ReplaceAllString(buf.String(), "")
	want := "NAME       STATUS    AGE\n" +
		"node-a     Ready     10d\n" +
		"node-bbbb  NotReady  3d\n"
	if plain != want {
		t.Fatalf("colored table misaligned:\ngot (de-colored):\n%q\nwant:\n%q", plain, want)
	}
}

func TestTableHeaderBoldWhenEnabled(t *testing.T) {
	var buf bytes.Buffer
	tbl := NewTable(&buf, NewPainter(Flags{Color: true}), "NAME")
	tbl.Row("x")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "\x1b[1mNAME\x1b[0m") {
		t.Fatalf("header not bold: %q", buf.String())
	}
}

// benchRows builds the shape of `klens reqlim -A` on a mid-size cluster: 20k
// container rows over 8 columns, with the resource cells colored.
func benchRows(n int) [][]string {
	rows := make([][]string, n)
	for i := range rows {
		rows[i] = []string{
			"namespace-" + strconv.Itoa(i%200),
			"deployment-abcdef-" + strconv.Itoa(i),
			"container", "app",
			"\x1b[32m100m\x1b[0m", "500m",
			"\x1b[33m128Mi\x1b[0m", "512Mi",
		}
	}
	return rows
}

func BenchmarkVisibleWidth(b *testing.B) {
	rows := benchRows(20000)
	b.ReportAllocs()
	for b.Loop() {
		total := 0
		for _, r := range rows {
			for _, c := range r {
				total += visibleWidth(c)
			}
		}
		_ = total
	}
}

func BenchmarkTableFlush(b *testing.B) {
	rows := benchRows(20000)
	b.ReportAllocs()
	for b.Loop() {
		t := NewTable(io.Discard, Painter{enabled: true},
			"NS", "POD", "CONTAINER", "KIND", "REQ_CPU", "LIM_CPU", "REQ_MEM", "LIM_MEM")
		for _, r := range rows {
			t.Row(r...)
		}
		t.SortBy("pod")
		if err := t.Flush(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTableFilterBy(t *testing.T) {
	tests := []struct {
		name    string
		columns []string
		names   []string
		want    []string
	}{
		{"exact", []string{"name"}, []string{"kafka"}, []string{"kafka"}},
		{"glob", []string{"name"}, []string{"kafka*"}, []string{"kafka", "kafka-exporter"}},
		{"several names", []string{"name"}, []string{"api", "kafka"}, []string{"kafka", "api"}},
		{"any column", []string{"pod", "name"}, []string{"api"}, []string{"api"}},
		{"no match", []string{"name"}, []string{"nope"}, nil},
		{"no names keeps all", []string{"name"}, nil, []string{"kafka", "kafka-exporter", "api"}},
		{"absent column keeps all", []string{"pod"}, []string{"api"}, []string{"kafka", "kafka-exporter", "api"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tbl := NewTable(&buf, NewPainter(Flags{Color: true}), "NAME", "VERDICT")
			for _, n := range []string{"kafka", "kafka-exporter", "api"} {
				tbl.Row(NewPainter(Flags{Color: true}).OK(n), "OK")
			}
			tbl.FilterBy(tc.columns, tc.names)
			if err := tbl.Flush(); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")[1:]
			var got []string
			for _, l := range lines {
				got = append(got, strings.Fields(stripANSI(l))[0])
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTableEscapesControlCharacters(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"escape sequence", "a\x1b[2Jb", `a\x1b[2Jb`},
		{"forged row", "web\nprod  db  OK", `web\nprod  db  OK`},
		{"carriage return", "bad\rok", `bad\rok`},
		{"C1 control", "a\u009bb", `a\u009bb`},
		{"bidi override", "a\u202eb", `a\u202eb`},
		{"invalid UTF-8", "a\xffb", `a\xffb`},
		{"accents kept", "caf\u00e9", "caf\u00e9"},
		{"replacement char kept", "a\ufffdb", "a\ufffdb"},
		{"color code while color is off", ansiRed + "x", `\x1b[31mx`},
	} {
		if got := (Painter{}).sanitize(tc.in, false); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	paint := Painter{enabled: true}
	if got := paint.Escape(paint.Bad("x")); got != ansiRed+"x"+ansiReset {
		t.Errorf("the painter's own colors must survive, got %q", got)
	}
	if got, want := paint.Escape(ansiGreen+"OK"+ansiReset), `\x1b[32mOK\x1b[0m`; got != want {
		t.Errorf("a forged color must be escaped: got %q, want %q", got, want)
	}
	if got, want := paint.Escape("n "+paint.Bad("x"+ansiReset+ansiGreen+"y")), "n "+ansiRed+`x\x1b[0m\x1b[32my`+ansiReset; got != want {
		t.Errorf("a forged color inside a painted cell must be escaped: got %q, want %q", got, want)
	}
	if got := paint.sanitize("\x1b[5mx", false); got != `\x1b[5mx` {
		t.Errorf("a foreign sequence must not survive with color on, got %q", got)
	}
}

func TestTableCapsCellWidth(t *testing.T) {
	long := strings.Repeat("\u00e9", 5000)
	paint := NewPainter(Flags{Color: true})
	var buf bytes.Buffer
	tbl := NewTable(&buf, paint, "NAME", "NOTE")
	tbl.Row(paint.Bad(long), long)
	tbl.Row("web", "x")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, buf.String())
	want := ansiRed + strings.Repeat("\u00e9", maxCellWidth-len(ellipsis)) + ellipsis + ansiReset + "  " + long
	if rows[0] != want {
		t.Errorf("want the first column cut and still reset, the last whole, got %d columns", visibleWidth(rows[0]))
	}
	if got := visibleWidth(rows[1]); got != maxCellWidth+tableGap+1 {
		t.Errorf("short row is %d columns wide, want it aligned on the cap", got)
	}

	buf.Reset()
	tbl = NewTable(&buf, NewPainter(Flags{}), "NAME", "NOTE")
	tbl.Row(long, "x")
	if err := tbl.Flush(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), long) {
		t.Error("a row alone in its table must not be cut")
	}
}

func TestTruncate(t *testing.T) {
	for _, s := range []string{"", "web", strings.Repeat("a", maxCellWidth), ansiRed + strings.Repeat("a", maxCellWidth) + ansiReset} {
		if got := truncate(s); got != s {
			t.Errorf("%d columns must be kept as is", visibleWidth(s))
		}
	}
	// The cut can fall exactly on a color boundary.
	half := strings.Repeat("a", maxCellWidth-len(ellipsis))
	want := ansiRed + half + ansiReset + ansiGreen + ellipsis + ansiReset
	if got := truncate(ansiRed + half + ansiReset + ansiGreen + "bbbb" + ansiReset); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMatchesAny(t *testing.T) {
	for _, tc := range []struct {
		pattern, s string
		want       bool
	}{
		{"web", "web", true},
		{"web", "Deployment/web", true},
		{"Deployment/web", "Deployment/web", true},
		{"Deployment/*", "Deployment/web", true},
		{"*nginx*", "library/ingress/nginx-controller", true},
		{"nginx", "library/nginx", true},
		{"library", "library/nginx", false},
		{"we", "web", false},
	} {
		if got := MatchesAny([]string{tc.pattern}, tc.s); got != tc.want {
			t.Errorf("MatchesAny(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestTableSortsByUnit(t *testing.T) {
	for _, tc := range []struct {
		name string
		reg  func(*Table)
		in   []string
		want []string
	}{
		{"quantity", func(t *Table) { t.SortQuantity("V") }, []string{"1Gi", "2", "250m", "none", "512Mi", "1.5KiB"}, []string{"none", "250m", "2", "1.5KiB", "512Mi", "1Gi"}},
		{"age", func(t *Table) { t.SortAge("V") }, []string{"2d", "10m", "3h20m", "-", "45s", "1y"}, []string{"-", "45s", "10m", "3h20m", "2d", "1y"}},
		{"number with placeholder", func(*Table) {}, []string{"10", "none", "9"}, []string{"none", "9", "10"}},
	} {
		var out strings.Builder
		tbl := NewTable(&out, Painter{}, "V")
		for _, v := range tc.in {
			tbl.Row(v)
		}
		tc.reg(tbl)
		tbl.SortBy("v")
		if err := tbl.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := strings.Fields(out.String())[1:]; !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
