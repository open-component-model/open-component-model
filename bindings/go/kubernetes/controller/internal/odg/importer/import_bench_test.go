package importer_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacytest"
)

// tierEnv is the environment variable that turns the benchmarks which need PostgreSQL
// on, as for the benchmarks of the store (integration/odg/bench).
const tierEnv = "ODG_BENCH_TIER"

// BenchmarkImport imports a synthetic legacy database (legacytest.Synthetic) into an
// empty database of the service and reports how fast each phase went: legacy rows per
// second for the phases rows and legacy_effective, findings in their usages per second
// for the phase reassess.
//
// Like the benchmarks of the store it needs a PostgreSQL container and runs only with
// ODG_BENCH_TIER: "m" imports 100 000 rows, "l" a million. Both databases are on the
// server of the tests, which does not flush to disk; a batch is one commit of thousands
// of rows, so that matters little.
func BenchmarkImport(b *testing.B) {
	rows := map[string]int{"m": 100_000, "l": 1_000_000}[os.Getenv(tierEnv)]
	if rows == 0 {
		b.Skipf("needs a PostgreSQL container: runs with %s=m or %s=l", tierEnv, tierEnv)
	}
	for b.Loop() {
		b.StopTimer()
		db, legacy := newTarget(b), legacytest.New(b)
		mix := synthetic(b, db, legacy, rows)
		b.StartTimer()

		report, err := run(b, b.Context(), db, legacy, nil)

		b.StopTimer()
		require.NoError(b, err)
		require.EqualValues(b, mix.Findings, report.LegacyStates)
		for _, phase := range report.Phases {
			unit := "rows/s"
			if phase.Phase == importer.PhaseReassess {
				unit = "pairs/s"
			}
			b.ReportMetric(phase.Rate(), phase.Phase+"-"+unit)
			b.ReportMetric(phase.Duration.Seconds(), phase.Phase+"-s")
		}
		b.StartTimer()
	}
}
