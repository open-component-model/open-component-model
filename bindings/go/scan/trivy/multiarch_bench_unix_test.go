//go:build unix

package trivy

import (
	"bytes"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

// BenchmarkTrivyMultiArch is benchmark B13: the real trivy on real multi-platform
// images (see envLayouts), platform after platform as the driver does it, and two
// platforms at a time. It decides whether scanning platforms concurrently is worth a
// setting: only if two at a time are at least 1.6 times faster with at most 1.5 times
// the memory.
//
// It reports seconds per platform and, as peak-RSS-MB, the memory trivy needs at once:
// the largest resident set of one run, or of the two largest runs when two run at a
// time (an upper bound: they need not peak together). The layout is unpacked once per
// platform outside the measurement, so that concurrent runs do not share a directory.
func BenchmarkTrivyMultiArch(b *testing.B) {
	scanner := realScanner(b)
	layouts := realLayouts(b)
	if len(layouts) == 0 {
		b.Skip("no real images: set " + envLayouts)
	}

	for i, content := range layouts {
		target := scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}}
		first, cleanup, err := clitool.Units(b.Context(), target, b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(cleanup)
		// One unpacked layout per platform, each narrowed to its platform.
		units := make([]clitool.Unit, len(first))
		for platform := range first {
			copies, cleanup, err := clitool.Units(b.Context(), target, b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(cleanup)
			units[platform] = copies[platform]
			if err := units[platform].Activate(); err != nil {
				b.Fatal(err)
			}
		}

		for _, concurrency := range []int{1, 2} {
			name := "layout=" + strconv.Itoa(i) + "/platforms=" + strconv.Itoa(len(units)) + "/concurrency=" + strconv.Itoa(concurrency)
			b.Run(name, func(b *testing.B) {
				var peak float64
				started := time.Now()
				runs := 0
				for b.Loop() {
					peak = max(peak, runTrivy(b, scanner, units, concurrency))
					runs++
				}
				b.ReportMetric(time.Since(started).Seconds()/float64(runs*len(units)), "s/platform")
				b.ReportMetric(peak, "peak-RSS-MB")
			})
		}
	}
}

// runTrivy runs the real trivy on every unit, concurrency at a time, and returns the
// memory the runs need at once in MiB.
func runTrivy(b *testing.B, scanner *Scanner, units []clitool.Unit, concurrency int) float64 {
	b.Helper()
	var (
		group     sync.WaitGroup
		mu        sync.Mutex
		resident  []float64
		failures  []string
		semaphore = make(chan struct{}, concurrency)
	)
	for _, unit := range units {
		semaphore <- struct{}{}
		group.Go(func() {
			defer func() { <-semaphore }()
			var stderr bytes.Buffer
			cmd := exec.CommandContext(b.Context(), scanner.binary, scanner.scanArgs(unit)...)
			cmd.Stderr = &stderr
			err := cmd.Run()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, unit.Platform+": "+err.Error()+": "+stderr.String())
				return
			}
			if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
				resident = append(resident, maxRSSMiB(usage))
			}
		})
	}
	group.Wait()
	if len(failures) > 0 {
		b.Fatal(failures)
	}
	slices.Sort(resident)
	slices.Reverse(resident)
	var atOnce float64
	for _, rss := range resident[:min(concurrency, len(resident))] {
		atOnce += rss
	}
	return atOnce
}

// maxRSSMiB returns the largest resident set of a process in MiB. The unit of the
// counter depends on the system: bytes on macOS, KiB elsewhere.
func maxRSSMiB(usage *syscall.Rusage) float64 {
	if runtime.GOOS == "darwin" {
		return float64(usage.Maxrss) / (1 << 20)
	}
	return float64(usage.Maxrss) / (1 << 10)
}
