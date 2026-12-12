package bench

import (
	"sort"

	"wayfinder/internal/transfer"
)

// mean returns the arithmetic mean of a non-empty slice.
func mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var total float64
	for _, value := range values {
		total += value
	}
	return total / float64(len(values))
}

// percentile returns the linear-interpolated percentile of the supplied values.
// It uses nearest-rank on the sorted sample, which is well defined for the small
// request counts a local prototype can execute and never invents a value for an
// empty sample.
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	// Nearest-rank percentile: the smallest value at or above the p-th
	// position of the sorted sample.
	rank := int(float64(len(sorted))*p + 0.999999)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func minOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	best := values[0]
	for _, value := range values[1:] {
		if value < best {
			best = value
		}
	}
	return best
}

func maxOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	best := values[0]
	for _, value := range values[1:] {
		if value > best {
			best = value
		}
	}
	return best
}

// summarize aggregates the whole run. It never asserts which strategy is
// better; it only records how many scenarios showed any measured difference.
func summarize(report Report) Summary {
	summary := Summary{
		Scenarios:  len(report.Scenarios),
		Strategies: len(report.Config.Strategies),
	}
	for _, scenario := range report.Scenarios {
		if !scenario.Executed {
			summary.SkippedScenarios++
			continue
		}
		summary.ExecutedScenarios++
		var baseline *StrategyResult
		differs := false
		for i := range scenario.Strategies {
			strategy := scenario.Strategies[i]
			summary.TotalRequests += strategy.Requests
			summary.TotalTransfers += strategy.SuccessfulTransfers
			summary.TotalFailedTransfers += strategy.FailedTransfers
			summary.TotalFallbacks += strategy.FallbackCount
			summary.TotalRegistryFallbacks += strategy.RegistryFallbacks
			summary.TotalBytes += strategy.BytesTransferred
			if baseline == nil {
				baseline = &scenario.Strategies[i]
				continue
			}
			if metricsDiffer(*baseline, strategy) {
				differs = true
			}
		}
		if differs {
			summary.ObservedDifferences++
		}
	}
	return summary
}

// metricsDiffer reports whether any measured metric changed between two
// strategies in the same scenario.
func metricsDiffer(a, b StrategyResult) bool {
	return a.AverageTransferMs != b.AverageTransferMs ||
		a.P95TransferMs != b.P95TransferMs ||
		a.MedianTransferMs != b.MedianTransferMs ||
		a.FailureRate != b.FailureRate ||
		a.FallbackRate != b.FallbackRate ||
		a.RegistryFallbacks != b.RegistryFallbacks ||
		a.BytesTransferred != b.BytesTransferred
}

// StrategyByName resolves a configured strategy label. The benchmark compares
// the existing transfer strategies; no scoring behaviour differs between them
// beyond the intended selection strategy.
func (c Config) StrategyByName(name string) transfer.Strategy {
	for _, strategy := range c.Strategies {
		if string(strategy) == name {
			return strategy
		}
	}
	return transfer.Strategy(name)
}

// strategyLabels returns the configured strategies as strings.
func (c Config) strategyLabels() []string {
	out := make([]string, 0, len(c.Strategies))
	for _, strategy := range c.Strategies {
		out = append(out, string(strategy))
	}
	return out
}
