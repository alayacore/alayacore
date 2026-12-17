package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// requireQuietAllocMeasurement skips a cost assertion in a build whose runtime
// allocates on its own account.
//
// The cost tests below read runtime.MemStats / testing.AllocsPerRun, which
// count the whole process. Under -race the detector's runtime allocates while
// the measurement window is open, and the only bound loose enough to absorb
// that is too loose to be worth asserting. The plain build is quiet, and it is
// what CI runs as `go test ./...`, so that is where the contract is checked;
// this build keeps the behavioral tests and skips the pricing ones. (The
// standard library makes the same split with internal/race.Enabled.)
func requireQuietAllocMeasurement(t *testing.T) {
	t.Helper()
	if raceDetectorEnabled {
		t.Skip("allocation counts are process-wide and the -race runtime allocates too; this contract is asserted in the plain build (go test ./...)")
	}
}

// TestCutsCostTheCutNotTheString is the allocation contract behind the
// cutters, and the guard on the bug it replaced. Take and Tail used
// to answer from a materialized []cluster of the whole string, so a 30-cell
// head of a long message cost one struct and one substring per cluster —
// 245 KB and 45μs for a 2 KB string, twice, on the per-frame path of every
// folded text window, and ~1 ms and 4 MB per keystroke at the end of a long
// prompt line (docs/internal/virtual-rendering-performance.md records both).
//
// A cut's cost has to follow its own budget, not the length of what it cuts.
// Time is machine-dependent and the budgets above are already covered by
// TestCutIsMaximalAndClusterAligned; the allocation count is the part a test
// can state exactly, and it is the part that regressed: one string returned,
// whatever the input, and zero for a fold that returns a number.
func TestCutsCostTheCutNotTheString(t *testing.T) {
	requireQuietAllocMeasurement(t)

	inputs := []struct {
		name string
		s    string
	}{
		{"100 wide clusters", strings.Repeat("中", 100)},
		{"10000 wide clusters", strings.Repeat("中", 10000)},
		{"200 ascii bytes", strings.Repeat("a", 200)},
		{"20000 ascii bytes", strings.Repeat("a", 20000)},
	}
	cuts := []struct {
		name string
		fn   func(string, int) string
	}{
		{"Take", cellwidth.Take},
		{"Tail", cellwidth.Tail},
		// The measured pair is what the summary paths actually cut with, so it
		// carries the same promise: measure allocates nothing, and the cut
		// allocates the piece it returns.
		{"Measured.Head", func(s string, n int) string { return cellwidth.Measure(s).Head(n) }},
		{"Measured.Tail", func(s string, n int) string { return cellwidth.Measure(s).Tail(n) }},
	}
	// The bound is a ceiling rather than an exact count because AllocsPerRun
	// reads process-wide mallocs and a shared machine adds noise to them. It
	// does not need to be tight to do its job: an implementation that
	// materializes the clusters reports one allocation per cluster, so ~10,000 on
	// the long inputs against a ceiling of 8. Same budget, 100x the clusters,
	// same bound — that pairing is what makes the cost follow the cut. (The
	// quiet build is the only one that measures: requireQuietAllocMeasurement.)
	const ceiling = 8
	for _, cut := range cuts {
		for _, budget := range []int{1, 20} {
			for _, in := range inputs {
				n := testing.AllocsPerRun(10, func() { _ = cut.fn(in.s, budget) })
				if n > ceiling {
					t.Errorf("%s(%s, %d) allocated %.0f times; a cut returns one string, it does not build a cluster per cell",
						cut.name, in.name, budget, n)
				}
			}
		}
	}
	folds := []struct {
		name string
		fn   func(string) int
	}{
		{"WidestCluster", cellwidth.WidestCluster},
		{"Width", cellwidth.Width},
		{"measure", func(s string) int { return cellwidth.Measure(s).Cells() }},
	}
	for _, fold := range folds {
		for _, in := range inputs {
			if n := testing.AllocsPerRun(10, func() { _ = fold.fn(in.s) }); n > ceiling {
				t.Errorf("%s(%s) allocated %.0f times; a fold over clusters builds nothing", fold.name, in.name, n)
			}
		}
	}
}
