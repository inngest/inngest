package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// jainsFairnessIndex returns Jain's Fairness Index in (0, 1] for non-negative
// allocations xs: 1.0 = perfect equality, 1/n = total monopoly by one entity.
func jainsFairnessIndex(xs []float64) float64 {
	if len(xs) == 0 {
		return 1.0
	}
	var sum, sumSq float64
	for _, x := range xs {
		sum += x
		sumSq += x * x
	}
	if sumSq == 0 {
		return 1.0
	}
	return (sum * sum) / (float64(len(xs)) * sumSq)
}

func percentileInt(sorted []int, p float64) int {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// fairnessModelReport is optionally written when READYHUB_FAIRNESS_JSON is set
// so visualization scripts consume exact measured ReadyHub simulation outputs.
type fairnessModelReport struct {
	Model1L1Whale    []fairnessWhaleRow      `json:"model1_l1_whale"`
	Model2L2L3Skew   []fairnessEnvSkewRow    `json:"model2_l2_l3_skew"`
	Model3L5Fanout   []fairnessL5Row         `json:"model3_l5_fanout"`
	Model4Priority   []fairnessPriorityRow   `json:"model4_priority"`
	Model5Coexist    fairnessCoexistRow      `json:"model5_coexist"`
	Model6ProdShape  []fairnessProdShapeRow  `json:"model6_inngest_prod_shape"`
}

type fairnessWhaleRow struct {
	Label             string  `json:"label"`
	L1Cap             int     `json:"l1_cap"`
	WhaleWeightedPct  float64 `json:"whale_weighted_pct"`
	SmallWeightedPct  float64 `json:"small_weighted_pct"` // per single small tenant
	WhaleTotalPct     float64 `json:"whale_total_pct"`
	SmallTotalPct     float64 `json:"small_total_pct"`
	JainsWeighted     float64 `json:"jains_weighted"`
	JainsTotal        float64 `json:"jains_total"`
	DominanceRatio    float64 `json:"dominance_ratio"` // whale / avg(small) on weighted lane
	SmallP50DrainTick int     `json:"small_p50_drain_tick"`
	SmallP95DrainTick int     `json:"small_p95_drain_tick"`
	SmallP99DrainTick int     `json:"small_p99_drain_tick"`
}

type fairnessEnvSkewRow struct {
	Label            string  `json:"label"`
	L2Cap            int     `json:"l2_cap"`
	L3Cap            int     `json:"l3_cap"`
	ProdWeightedPct  float64 `json:"prod_weighted_pct"`
	PreviewAvgPct    float64 `json:"preview_avg_pct"`
	ProdToPreviewRat float64 `json:"prod_to_preview_ratio"`
	EnvJainsWeighted float64 `json:"env_jains_weighted"`
}

type fairnessL5Row struct {
	Label            string  `json:"label"`
	L4Cap            int     `json:"l4_cap"`
	WideWeightedPct  float64 `json:"wide_weighted_pct"`
	SingleAvgPct     float64 `json:"single_avg_pct"`
	WideToSingleRat  float64 `json:"wide_to_single_ratio"`
	FnJainsWeighted  float64 `json:"fn_jains_weighted"`
}

type fairnessPriorityRow struct {
	Scenario         string  `json:"scenario"`
	TargetWeighted   float64 `json:"target_weighted_pct"`
	TargetExpected   float64 `json:"target_expected_weighted_pct"`
	TargetTotalPct   float64 `json:"target_total_pct"`
	OtherAvgTotalPct float64 `json:"other_avg_total_pct"`
}

type fairnessCoexistRow struct {
	GlobalWorkers    int     `json:"global_workers"`
	ScopedVIPWorkers int     `json:"scoped_vip_workers"`
	VIPTotalSharePct float64 `json:"vip_total_share_pct"`
	WhaleSharePct    float64 `json:"whale_share_pct"`
	VIPGlobalShare   float64 `json:"vip_from_global_pct"`
	VIPScopedShare   float64 `json:"vip_from_scoped_pct"`
	ScopedLeakCount  int     `json:"scoped_leak_count"`
}

type fairnessProdShapeRow struct {
	Scenario           string  `json:"scenario"`
	PrimaryMetricLabel string  `json:"primary_metric_label"`
	MeasuredPct        float64 `json:"measured_pct"`
	ExpectedPct        float64 `json:"expected_pct"`
	SecondaryLabel     string  `json:"secondary_label"`
	SecondaryPct       float64 `json:"secondary_pct"`
	SecondaryExpected  float64 `json:"secondary_expected_pct"`
}

func TestReadyHub_StatisticalFairnessModels(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	var report fairnessModelReport

	// -------------------------------------------------------------------------
	// Model 1: L1 Whale (1,000 due functions across 10 envs) vs 10 Small Tenants
	// (1 due function each). Compares L1Cap = 1 (default), 2, 4, and 1000
	// (emulating legacy flat L4 behavior when whale spreads across 1,000 L4s).
	// -------------------------------------------------------------------------
	t.Run("Model1_L1WhaleVsSmallTenants", func(t *testing.T) {
		const (
			whaleFns     = 1_000
			smallTenants = 10
			samplePicks  = 40_000
		)
		configs := []struct {
			label       string
			l1Cap       int
			legacyFlat  bool // if true, put whale's 1000 fns on 1000 distinct synthetic L1s to emulate pre-L1 flat hub
			wantSmallLo float64
			wantSmallHi float64
		}{
			{label: "Legacy flat L4 (no L1 tier)", l1Cap: 1, legacyFlat: true, wantSmallLo: 0.0, wantSmallHi: 0.005},
			{label: "L1Cap=1 (default strict 1:1)", l1Cap: 1, wantSmallLo: 0.075, wantSmallHi: 0.110},
			{label: "L1Cap=2 (2:1 bounded)", l1Cap: 2, wantSmallLo: 0.070, wantSmallHi: 0.100},
			{label: "L1Cap=4 (4:1 bounded)", l1Cap: 4, wantSmallLo: 0.060, wantSmallHi: 0.085},
		}

		for _, cfg := range configs {
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:      clk,
				L1ScopeCap: cfg.l1Cap,
				L2ScopeCap: 4,
				L3ScopeCap: 4,
				ScopeCap:   4,
			})

			// Whale tenant (L1=1) has 1,000 functions spread across 10 envs (100 fns/env),
			// slightly older (-100ms) so it also tests the 25% earliest-due lane pressure.
			for fn := uint32(1); fn <= whaleFns; fn++ {
				l1 := uint32(1)
				l2 := uint32(1 + (fn % 10))
				if cfg.legacyFlat {
					// Emulate pre-L1 flat L4 where every whale function competed directly as its own top-level node.
					l1 = 10_000 + fn
					l2 = 1
				}
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(l1, l2, 1, fn, 1),
					MinAtMS:  nowMS - 100,
					Count:    1,
					Priority: 100,
				})
			}
			// 10 small tenants (L1 = 2..11), 1 function each.
			for st := uint32(2); st < 2+smallTenants; st++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(st, 1, 1, 1, 1),
					MinAtMS:  nowMS - 50,
					Count:    1,
					Priority: 100,
				})
			}

			tenantWeighted := make([]float64, 1+smallTenants) // [0]=whale, [1..10]=small
			tenantTotal := make([]float64, 1+smallTenants)
			weightedTotal := 0
			for range samplePicks {
				seq := hub.SelectSeq()
				ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				idx := 0
				l1Val := uint32(ptr.Scope.L1[12])<<24 | uint32(ptr.Scope.L1[13])<<16 | uint32(ptr.Scope.L1[14])<<8 | uint32(ptr.Scope.L1[15])
				if l1Val >= 2 && l1Val < 2+smallTenants {
					idx = int(l1Val - 1)
				}
				tenantTotal[idx]++
				if seq%queue.EarliestDuePickInterval != 0 {
					tenantWeighted[idx]++
					weightedTotal++
				}
			}

			// Measure drain latency (picks until a newly-arriving small tenant gets its first dispatch)
			// over 200 trials with a fresh small tenant arriving behind the whale's older backlog.
			drainTicks := make([]int, 0, 200)
			for trial := range 200 {
				probePtr := testHierPtr(uint32(500+trial), 1, 1, 1, 1)
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  probePtr,
					MinAtMS:  nowMS - 10,
					Count:    1,
					Priority: 100,
				})
				ticks := 0
				for ticks < 5_000 {
					ticks++
					p, _, _, _, ok := hub.SelectNext(nowMS, 0)
					if !ok {
						break
					}
					if p == probePtr {
						break
					}
				}
				drainTicks = append(drainTicks, ticks)
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: probePtr})
			}
			slices.Sort(drainTicks)
			hub.Close()

			whaleWPct := tenantWeighted[0] / float64(weightedTotal)
			var smallWSum, smallTSum float64
			for i := 1; i <= smallTenants; i++ {
				smallWSum += tenantWeighted[i]
				smallTSum += tenantTotal[i]
			}
			smallAvgWPct := (smallWSum / float64(smallTenants)) / float64(weightedTotal)
			whaleTPct := tenantTotal[0] / float64(samplePicks)
			smallAvgTPct := (smallTSum / float64(smallTenants)) / float64(samplePicks)
			domRatio := whaleWPct / math.Max(smallAvgWPct, 1e-9)

			row := fairnessWhaleRow{
				Label:             cfg.label,
				L1Cap:             cfg.l1Cap,
				WhaleWeightedPct:  whaleWPct * 100,
				SmallWeightedPct:  smallAvgWPct * 100,
				WhaleTotalPct:     whaleTPct * 100,
				SmallTotalPct:     smallAvgTPct * 100,
				JainsWeighted:     jainsFairnessIndex(tenantWeighted),
				JainsTotal:        jainsFairnessIndex(tenantTotal),
				DominanceRatio:    domRatio,
				SmallP50DrainTick: percentileInt(drainTicks, 0.50),
				SmallP95DrainTick: percentileInt(drainTicks, 0.95),
				SmallP99DrainTick: percentileInt(drainTicks, 0.99),
			}
			report.Model1L1Whale = append(report.Model1L1Whale, row)
			t.Logf("%-30s | whaleW=%6.2f%% smallAvgW=%5.2f%% | ratio=%7.2fx | JainW=%.4f JainTot=%.4f | smallFirstPick p50=%d p95=%d p99=%d",
				row.Label, row.WhaleWeightedPct, row.SmallWeightedPct, row.DominanceRatio,
				row.JainsWeighted, row.JainsTotal, row.SmallP50DrainTick, row.SmallP95DrainTick, row.SmallP99DrainTick)

			if smallAvgWPct < cfg.wantSmallLo || smallAvgWPct > cfg.wantSmallHi {
				t.Fatalf("%s: smallAvgWeighted=%.4f outside [%.4f, %.4f]", cfg.label, smallAvgWPct, cfg.wantSmallLo, cfg.wantSmallHi)
			}
		}
	})

	// -------------------------------------------------------------------------
	// Model 2: L2/L3 Skew inside 1 Account (1 Prod Env with 1 App & 2 Fns vs
	// 50 Preview Envs with 4 Apps & 1 Fn each = 200 preview functions).
	// -------------------------------------------------------------------------
	t.Run("Model2_L2L3ProdVsPreviewEnvs", func(t *testing.T) {
		const (
			previewEnvs = 50
			samplePicks = 40_000
		)
		configs := []struct {
			label string
			l2Cap int
			l3Cap int
		}{
			{label: "L2Cap=1, L3Cap=1 (strict per-env)", l2Cap: 1, l3Cap: 1},
			{label: "L2Cap=1, L3Cap=4 (default)", l2Cap: 1, l3Cap: 4},
			{label: "L2Cap=4, L3Cap=4", l2Cap: 4, l3Cap: 4},
			{label: "L2Cap=100, L3Cap=100 (uncapped L2/L3)", l2Cap: 100, l3Cap: 100},
		}

		for _, cfg := range configs {
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:      clk,
				L1ScopeCap: 1,
				L2ScopeCap: cfg.l2Cap,
				L3ScopeCap: cfg.l3Cap,
				ScopeCap:   4,
			})

			// Prod Env (L2=1): 1 App (L3=1), 2 functions.
			for fn := uint32(1); fn <= 2; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(1, 1, 1, fn, 1),
					MinAtMS:  nowMS - 10,
					Count:    1,
					Priority: 100,
				})
			}
			// 50 Preview Envs (L2=2..51): each has 4 Apps (L3=1..4) with 1 function each.
			for env := uint32(2); env < 2+previewEnvs; env++ {
				for app := uint32(1); app <= 4; app++ {
					hub.OnReadyEvent(queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  testHierPtr(1, env, app, env*10+app, 1),
						MinAtMS:  nowMS - 10,
						Count:    1,
						Priority: 100,
					})
				}
			}

			envHits := make([]float64, 1+previewEnvs)
			weighted := 0
			for range samplePicks {
				seq := hub.SelectSeq()
				ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				l2Val := uint32(ptr.Scope.L2[12])<<24 | uint32(ptr.Scope.L2[13])<<16 | uint32(ptr.Scope.L2[14])<<8 | uint32(ptr.Scope.L2[15])
				envHits[int(l2Val-1)]++
				weighted++
			}
			hub.Close()

			prodPct := (envHits[0] / float64(weighted)) * 100
			var prevSum float64
			for i := 1; i <= previewEnvs; i++ {
				prevSum += envHits[i]
			}
			prevAvgPct := ((prevSum / float64(previewEnvs)) / float64(weighted)) * 100
			row := fairnessEnvSkewRow{
				Label:            cfg.label,
				L2Cap:            cfg.l2Cap,
				L3Cap:            cfg.l3Cap,
				ProdWeightedPct:  prodPct,
				PreviewAvgPct:    prevAvgPct,
				ProdToPreviewRat: prodPct / math.Max(prevAvgPct, 1e-9),
				EnvJainsWeighted: jainsFairnessIndex(envHits),
			}
			report.Model2L2L3Skew = append(report.Model2L2L3Skew, row)
			t.Logf("%-38s | prodEnvW=%5.2f%% previewAvgW=%5.2f%% | prod/preview=%.2fx | envJain=%.4f",
				row.Label, row.ProdWeightedPct, row.PreviewAvgPct, row.ProdToPreviewRat, row.EnvJainsWeighted)

			// Under L2Cap=1, Prod (1 app) and each Preview (4 apps) must have ~1:1 share.
			if cfg.l2Cap == 1 && (row.ProdToPreviewRat < 0.75 || row.ProdToPreviewRat > 1.25) {
				t.Fatalf("%s: expected ~1.0x prod/preview ratio, got %.2fx", cfg.label, row.ProdToPreviewRat)
			}
		}
	})

	// -------------------------------------------------------------------------
	// Model 3: L5 Key-Queue Fan-Out inside 1 App (1 wide function with 2,500
	// buckets vs 10 single-bucket functions).
	// -------------------------------------------------------------------------
	t.Run("Model3_L5KeyQueueFanout", func(t *testing.T) {
		const (
			wideBuckets = 2_500
			singleFns   = 10
			samplePicks = 40_000
		)
		for _, l4Cap := range []int{1, 2, 4, 16, 2_500} {
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:      clk,
				L1ScopeCap: 1,
				L2ScopeCap: 4,
				L3ScopeCap: 4,
				ScopeCap:   l4Cap,
			})

			for b := uint64(1); b <= wideBuckets; b++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(1, 1, 1, 1, b),
					MinAtMS:  nowMS - 10,
					Count:    1,
					Priority: 100,
				})
			}
			for fn := uint32(2); fn < 2+singleFns; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(1, 1, 1, fn, 1),
					MinAtMS:  nowMS - 10,
					Count:    1,
					Priority: 100,
				})
			}

			fnHits := make([]float64, 1+singleFns)
			weighted := 0
			for range samplePicks {
				seq := hub.SelectSeq()
				ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				l4Val := uint32(ptr.Scope.L4[12])<<24 | uint32(ptr.Scope.L4[13])<<16 | uint32(ptr.Scope.L4[14])<<8 | uint32(ptr.Scope.L4[15])
				fnHits[int(l4Val-1)]++
				weighted++
			}
			hub.Close()

			widePct := (fnHits[0] / float64(weighted)) * 100
			var singleSum float64
			for i := 1; i <= singleFns; i++ {
				singleSum += fnHits[i]
			}
			singleAvgPct := ((singleSum / float64(singleFns)) / float64(weighted)) * 100
			row := fairnessL5Row{
				Label:           fmt.Sprintf("L4Cap=%d", l4Cap),
				L4Cap:           l4Cap,
				WideWeightedPct: widePct,
				SingleAvgPct:    singleAvgPct,
				WideToSingleRat: widePct / math.Max(singleAvgPct, 1e-9),
				FnJainsWeighted: jainsFairnessIndex(fnHits),
			}
			report.Model3L5Fanout = append(report.Model3L5Fanout, row)
			t.Logf("%-12s | wideFnW=%6.2f%% singleFnAvgW=%5.2f%% | wide/single=%7.2fx | fnJain=%.4f",
				row.Label, row.WideWeightedPct, row.SingleAvgPct, row.WideToSingleRat, row.FnJainsWeighted)

			// Verify measured ratio tracks theoretical min(wideBuckets, l4Cap) : 1.
			expectedRat := float64(min(wideBuckets, l4Cap))
			if math.Abs(row.WideToSingleRat-expectedRat)/expectedRat > 0.15 {
				t.Fatalf("L4Cap=%d: wide/single ratio = %.2fx, want ~%.2fx", l4Cap, row.WideToSingleRat, expectedRat)
			}
		}
	})

	// -------------------------------------------------------------------------
	// Model 4: Cross-Level Priority Differentiation & 25% Earliest-Due Lane
	// -------------------------------------------------------------------------
	t.Run("Model4_PriorityAndEarliestDueInteraction", func(t *testing.T) {
		const samplePicks = 40_000

		// 4A: Enterprise L1 (prio=500) vs 4 Standard L1s (prio=100), equal age.
		// Expected weighted share: 500 / (500 + 400) = 55.56%.
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolver(sc.ResolvePriority)

			for l1 := uint32(1); l1 <= 5; l1++ {
				for fn := uint32(1); fn <= 20; fn++ {
					hub.OnReadyEvent(queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  testHierPtr(l1, 1, 1, fn, 1),
						MinAtMS:  nowMS - 10,
						Count:    1,
						Priority: 100,
					})
				}
			}
			entL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			sc.ApplySetPriority(queue.ScopeLevelL1, entL1, queue.PointerKey{}, 500, 1, true)
			hub.OnScopePriorityChanged(queue.ScopeLevelL1, entL1, queue.PointerKey{})

			entW, totW, entTot := 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				isEnt := p.Scope.L1 == entL1
				if isEnt {
					entTot++
				}
				if seq%queue.EarliestDuePickInterval != 0 {
					totW++
					if isEnt {
						entW++
					}
				}
			}
			hub.Close()

			gotW := (float64(entW) / float64(totW)) * 100
			wantW := (500.0 / 900.0) * 100
			row := fairnessPriorityRow{
				Scenario:         "Enterprise L1 (500) vs 4 Std L1 (100), equal age",
				TargetWeighted:   gotW,
				TargetExpected:   wantW,
				TargetTotalPct:   (float64(entTot) / float64(samplePicks)) * 100,
				OtherAvgTotalPct: ((1.0 - float64(entTot)/float64(samplePicks)) / 4.0) * 100,
			}
			report.Model4Priority = append(report.Model4Priority, row)
			t.Logf("%-54s | weighted=%.2f%% (want %.2f%%) total=%.2f%%", row.Scenario, row.TargetWeighted, row.TargetExpected, row.TargetTotalPct)
			if math.Abs(gotW-wantW) > 1.5 {
				t.Fatalf("4A enterprise weighted share = %.2f%%, want %.2f%%", gotW, wantW)
			}
		}

		// 4B: Same as 4A, except Standard L1 #2 has an older backlog (-1000ms),
		// capturing the 25% earliest-due lane while Enterprise retains 55.56% of the 75% weighted lane.
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolver(sc.ResolvePriority)

			for l1 := uint32(1); l1 <= 5; l1++ {
				at := nowMS - 10
				if l1 == 2 {
					at = nowMS - 1_000
				}
				for fn := uint32(1); fn <= 20; fn++ {
					hub.OnReadyEvent(queue.ReadyEvent{
						Kind:     queue.ReadyEventReady,
						Pointer:  testHierPtr(l1, 1, 1, fn, 1),
						MinAtMS:  at,
						Count:    1,
						Priority: 100,
					})
				}
			}
			entL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			sc.ApplySetPriority(queue.ScopeLevelL1, entL1, queue.PointerKey{}, 500, 1, true)
			hub.OnScopePriorityChanged(queue.ScopeLevelL1, entL1, queue.PointerKey{})

			entW, totW, entTot := 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				isEnt := p.Scope.L1 == entL1
				if isEnt {
					entTot++
				}
				if seq%queue.EarliestDuePickInterval != 0 {
					totW++
					if isEnt {
						entW++
					}
				}
			}
			hub.Close()

			gotW := (float64(entW) / float64(totW)) * 100
			wantW := (500.0 / 900.0) * 100
			row := fairnessPriorityRow{
				Scenario:         "Enterprise L1 (500) vs Std L1 #2 with older backlog",
				TargetWeighted:   gotW,
				TargetExpected:   wantW,
				TargetTotalPct:   (float64(entTot) / float64(samplePicks)) * 100,
				OtherAvgTotalPct: ((1.0 - float64(entTot)/float64(samplePicks)) / 4.0) * 100,
			}
			report.Model4Priority = append(report.Model4Priority, row)
			t.Logf("%-54s | weighted=%.2f%% (want %.2f%%) total=%.2f%%", row.Scenario, row.TargetWeighted, row.TargetExpected, row.TargetTotalPct)
			if math.Abs(gotW-wantW) > 1.5 {
				t.Fatalf("4B enterprise weighted share = %.2f%%, want %.2f%%", gotW, wantW)
			}
		}

		// 4C: Urgent L4 (prio=1000) inside a noisy tenant with 99 normal L4s (prio=100).
		// Expected intra-tenant weighted share: 1000 / (1000 + 99*100) = 9.17% (vs 0.92% per normal fn = 10x).
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolver(sc.ResolvePriority)

			for fn := uint32(1); fn <= 100; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:     queue.ReadyEventReady,
					Pointer:  testHierPtr(1, 1, 1, fn, 1),
					MinAtMS:  nowMS - 10,
					Count:    1,
					Priority: 100,
				})
			}
			urgentL4 := testHierPtr(1, 1, 1, 1, 1).Scope.L4
			sc.ApplySetPriority(queue.ScopeLevelL4, urgentL4, queue.PointerKey{}, 1000, 1, true)
			hub.OnScopePriorityChanged(queue.ScopeLevelL4, urgentL4, queue.PointerKey{})

			urgW, totW, urgTot := 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				isUrg := p.Scope.L4 == urgentL4
				if isUrg {
					urgTot++
				}
				if seq%queue.EarliestDuePickInterval != 0 {
					totW++
					if isUrg {
						urgW++
					}
				}
			}
			hub.Close()

			gotW := (float64(urgW) / float64(totW)) * 100
			wantW := (1000.0 / 10900.0) * 100
			row := fairnessPriorityRow{
				Scenario:         "Urgent L4 (1000) vs 99 Normal L4 (100) in same L1",
				TargetWeighted:   gotW,
				TargetExpected:   wantW,
				TargetTotalPct:   (float64(urgTot) / float64(samplePicks)) * 100,
				OtherAvgTotalPct: ((1.0 - float64(urgTot)/float64(samplePicks)) / 99.0) * 100,
			}
			report.Model4Priority = append(report.Model4Priority, row)
			t.Logf("%-54s | weighted=%.2f%% (want %.2f%%) total=%.2f%%", row.Scenario, row.TargetWeighted, row.TargetExpected, row.TargetTotalPct)
			if math.Abs(gotW-wantW) > 1.2 {
				t.Fatalf("4C urgent L4 weighted share = %.2f%%, want %.2f%%", gotW, wantW)
			}
		}
	})

	// -------------------------------------------------------------------------
	// Model 5: Dedicated Scoped L1 Poller + Global Workers Coexistence
	// -------------------------------------------------------------------------
	t.Run("Model5_ScopedAndGlobalWorkerCoexistence", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		nowMS := clk.NowMS()
		hub := NewReadyHub(clk, 0, 4)
		defer hub.Close()

		// Whale tenant (L1=1, 500 fns) + VIP tenant (L1=2, 10 fns).
		for fn := uint32(1); fn <= 500; fn++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  testHierPtr(1, 1, 1, fn, 1),
				MinAtMS:  nowMS - 10,
				Count:    1,
				Priority: 100,
			})
		}
		vipL1 := testHierPtr(2, 1, 1, 1, 1).Scope.L1
		for fn := uint32(1); fn <= 10; fn++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:     queue.ReadyEventReady,
				Pointer:  testHierPtr(2, 1, 1, fn, 1),
				MinAtMS:  nowMS - 10,
				Count:    1,
				Priority: 100,
			})
		}

		// Simulate 4 global workers + 1 dedicated VIP scoped worker running 5,000 rounds (25,000 picks).
		const (
			globalWorkers = 4
			scopedWorkers = 1
			rounds        = 5_000
		)
		vipFilter := queue.ScopeFilter{Level: queue.ScopeLevelL1, ScopeID: vipL1}
		vipFromGlobal, vipFromScoped, whaleHits, leaks := 0, 0, 0, 0
		for range rounds {
			for range globalWorkers {
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("global SelectNext returned ok=false")
				}
				if p.Scope.L1 == vipL1 {
					vipFromGlobal++
				} else {
					whaleHits++
				}
			}
			for range scopedWorkers {
				p, _, _, _, ok := hub.SelectNextForScope(vipFilter, nowMS, 0)
				if !ok {
					t.Fatal("scoped SelectNextForScope returned ok=false")
				}
				if p.Scope.L1 != vipL1 {
					leaks++
				} else {
					vipFromScoped++
				}
			}
		}

		total := float64((globalWorkers + scopedWorkers) * rounds)
		row := fairnessCoexistRow{
			GlobalWorkers:    globalWorkers,
			ScopedVIPWorkers: scopedWorkers,
			VIPTotalSharePct: (float64(vipFromGlobal+vipFromScoped) / total) * 100,
			WhaleSharePct:    (float64(whaleHits) / total) * 100,
			VIPGlobalShare:   (float64(vipFromGlobal) / total) * 100,
			VIPScopedShare:   (float64(vipFromScoped) / total) * 100,
			ScopedLeakCount:  leaks,
		}
		report.Model5Coexist = row
		t.Logf("4 global + 1 VIP scoped | VIP total=%.2f%% (global=%.2f%% + scoped=%.2f%%) | whale=%.2f%% | leaks=%d",
			row.VIPTotalSharePct, row.VIPGlobalShare, row.VIPScopedShare, row.WhaleSharePct, row.ScopedLeakCount)
		if leaks != 0 {
			t.Fatalf("scoped VIP poller leaked %d non-VIP pointers", leaks)
		}
	})

	// -------------------------------------------------------------------------
	// Model 6: Inngest Path A Production Shape (Strict Per-Tier Priority,
	// L1Cap=1, L2Cap=1, Billing Tiers + Prod/Preview Envs + 50:1 Active Skew)
	// -------------------------------------------------------------------------
	t.Run("Model6_InngestProdShape", func(t *testing.T) {
		const samplePicks = 40_000

		// 6A: Free-tier escalation immunity & exact 50/35/15 tier split.
		// Enterprise (500) + Pro (350) + unset Free whale (defaults to 150, 200 fns ALL setting L4=1000 & Pointer=1000).
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolvers(sc.ResolvePriority, sc.ResolveScopePriority)

			entL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			proL1 := testHierPtr(2, 1, 1, 1, 1).Scope.L1
			freeL1 := testHierPtr(3, 1, 1, 1, 1).Scope.L1
			sc.ApplySetPriority(queue.ScopeLevelL1, entL1, queue.PointerKey{}, queue.PriorityAccountEnterprise, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL1, proL1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
			// Intentionally leave freeL1 unset at L1 to verify unset non-zero L1 defaults to PriorityAccountFree (150).

			for fn := uint32(1); fn <= 5; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(1, 1, 1, fn, 1), MinAtMS: nowMS - 10, Count: 1})
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(2, 1, 1, fn, 1), MinAtMS: nowMS - 10, Count: 1})
			}
			for fn := uint32(1); fn <= 200; fn++ {
				p := testHierPtr(3, 1, 1, fn, 1)
				sc.ApplySetPriority(queue.ScopeLevelL4, p.Scope.L4, queue.PointerKey{}, 1000, 1, true)
				sc.ApplySetPriority(queue.ScopeLevelPointer, [16]byte{}, p, 1000, 1, true)
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: p, MinAtMS: nowMS - 10, Count: 1})
			}

			entW, proW, freeW, totW := 0, 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				totW++
				switch p.Scope.L1 {
				case entL1:
					entW++
				case proL1:
					proW++
				case freeL1:
					freeW++
				}
			}
			hub.Close()

			entPct := (float64(entW) / float64(totW)) * 100
			proPct := (float64(proW) / float64(totW)) * 100
			freePct := (float64(freeW) / float64(totW)) * 100
			sumTier := float64(queue.PriorityAccountEnterprise + queue.PriorityAccountPro + queue.PriorityAccountFree)
			wantEnt := (float64(queue.PriorityAccountEnterprise) / sumTier) * 100
			wantPro := (float64(queue.PriorityAccountPro) / sumTier) * 100
			wantFree := (float64(queue.PriorityAccountFree) / sumTier) * 100
			row := fairnessProdShapeRow{
				Scenario:           "6A: Unset Free whale (default 150, L4/L5=1000) vs Ent (500) + Pro (350)",
				PrimaryMetricLabel: "entWeightedPct",
				MeasuredPct:        entPct,
				ExpectedPct:        wantEnt,
				SecondaryLabel:     "freeWhaleWeightedPct",
				SecondaryPct:       freePct,
				SecondaryExpected:  wantFree,
			}
			report.Model6ProdShape = append(report.Model6ProdShape, row)
			t.Logf("%-58s | ent=%.2f%% (want %.2f%%) | pro=%.2f%% (want %.2f%%) | freeWhale=%.2f%% (want %.2f%%)",
				row.Scenario, entPct, wantEnt, proPct, wantPro, freePct, wantFree)
			if math.Abs(entPct-wantEnt) > 1.5 || math.Abs(proPct-wantPro) > 1.5 || math.Abs(freePct-wantFree) > 1.2 {
				t.Fatalf("6A escalation immunity/tier split failed: ent=%.2f%% (want %.2f%%) pro=%.2f%% (want %.2f%%) free=%.2f%% (want %.2f%%)",
					entPct, wantEnt, proPct, wantPro, freePct, wantFree)
			}
		}

		// 6B: Paying self-starvation immunity + Prod vs Preview 4:1 under Path A defaults (L2Cap=1).
		// Pro account (L1=350) has an older multi-app Preview env (L2=100, 4 apps x 5 fns, -5000ms)
		// and an urgent single-app Prod env (L2=400, 1 app x 2 fns, -10ms), competing against 4 Free accounts (L1=150).
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolver(sc.ResolvePriority)
			hub.SetScopePriorityResolver(sc.ResolveScopePriority)

			proL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			prodL2 := testHierPtr(1, 1, 1, 1, 1).Scope.L2
			prevL2 := testHierPtr(1, 2, 1, 1, 1).Scope.L2
			sc.ApplySetPriority(queue.ScopeLevelL1, proL1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL2, prodL2, queue.PointerKey{}, queue.PriorityEnvProduction, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL2, prevL2, queue.PointerKey{}, queue.PriorityEnvPreview, 1, true)

			for fn := uint32(1); fn <= 2; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(1, 1, 1, fn, 1), MinAtMS: nowMS - 10, Count: 1})
			}
			for app := uint32(1); app <= 4; app++ {
				for fn := uint32(1); fn <= 5; fn++ {
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(1, 2, app, app*100+fn, 1), MinAtMS: nowMS - 5_000, Count: 1})
				}
			}
			for l1 := uint32(2); l1 <= 5; l1++ {
				freeL1 := testHierPtr(l1, 1, 1, 1, 1).Scope.L1
				sc.ApplySetPriority(queue.ScopeLevelL1, freeL1, queue.PointerKey{}, queue.PriorityAccountFree, 1, true)
				for fn := uint32(1); fn <= 10; fn++ {
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(l1, 1, 1, fn, 1), MinAtMS: nowMS - 10, Count: 1})
				}
			}

			proW, prodW, prevW, totW := 0, 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				totW++
				if p.Scope.L1 == proL1 {
					proW++
					if p.Scope.L2 == prodL2 {
						prodW++
					} else {
						prevW++
					}
				}
			}
			hub.Close()

			proPct := (float64(proW) / float64(totW)) * 100
			prodWithinProPct := (float64(prodW) / float64(prodW+prevW)) * 100
			wantPro := (float64(queue.PriorityAccountPro) / float64(queue.PriorityAccountPro+4*queue.PriorityAccountFree)) * 100
			wantProd := (float64(queue.PriorityEnvProduction) / float64(queue.PriorityEnvProduction+queue.PriorityEnvPreview)) * 100
			row := fairnessProdShapeRow{
				Scenario:           "6B: Pro (old Preview=100 + Prod=400) vs 4 Free (150)",
				PrimaryMetricLabel: "proGlobalWeightedPct",
				MeasuredPct:        proPct,
				ExpectedPct:        wantPro,
				SecondaryLabel:     "prodWithinProPct",
				SecondaryPct:       prodWithinProPct,
				SecondaryExpected:  wantProd,
			}
			report.Model6ProdShape = append(report.Model6ProdShape, row)
			t.Logf("%-58s | proGlobal=%.2f%% (want %.2f%%) | prodWithinPro=%.2f%% (want %.2f%%)",
				row.Scenario, proPct, wantPro, prodWithinProPct, wantProd)
			if math.Abs(proPct-wantPro) > 1.5 || math.Abs(prodWithinProPct-wantProd) > 1.5 {
				t.Fatalf("6B self-starvation/prod-env failed: pro=%.2f%% (want %.2f%%) prodInPro=%.2f%% (want %.2f%%)",
					proPct, wantPro, prodWithinProPct, wantProd)
			}
		}

		// 6B (unset Preview under Enterprise): Prod (L2=400) vs unset Preview (defaults to 100)
		// under Enterprise (L1=500) must yield exact 4:1 (80%/20%) with zero L1->L2 priority inversion.
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolvers(sc.ResolvePriority, sc.ResolveScopePriority)

			entL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			prodL2 := testHierPtr(1, 1, 1, 1, 1).Scope.L2
			sc.ApplySetPriority(queue.ScopeLevelL1, entL1, queue.PointerKey{}, queue.PriorityAccountEnterprise, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL2, prodL2, queue.PointerKey{}, queue.PriorityEnvProduction, 1, true)
			// Intentionally leave Preview L2=2 unset so strict level-local L2 resolution keeps it at 100 (NOT 500).

			for fn := uint32(1); fn <= 2; fn++ {
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(1, 1, 1, fn, 1), MinAtMS: nowMS - 10, Count: 1})
			}
			for app := uint32(1); app <= 4; app++ {
				for fn := uint32(1); fn <= 5; fn++ {
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(1, 2, app, app*100+fn, 1), MinAtMS: nowMS - 10, Count: 1})
				}
			}

			prodW, prevW := 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				if p.Scope.L2 == prodL2 {
					prodW++
				} else {
					prevW++
				}
			}
			hub.Close()

			prodPct := (float64(prodW) / float64(prodW+prevW)) * 100
			prevPct := (float64(prevW) / float64(prodW+prevW)) * 100
			wantProd := (float64(queue.PriorityEnvProduction) / float64(queue.PriorityEnvProduction+queue.DefaultScopePriority)) * 100
			wantPrev := 100.0 - wantProd
			row := fairnessProdShapeRow{
				Scenario:           "6B-unset: Ent (500) Prod (400) vs unset Preview (100)",
				PrimaryMetricLabel: "prodWithinEntPct",
				MeasuredPct:        prodPct,
				ExpectedPct:        wantProd,
				SecondaryLabel:     "unsetPreviewWithinEntPct",
				SecondaryPct:       prevPct,
				SecondaryExpected:  wantPrev,
			}
			report.Model6ProdShape = append(report.Model6ProdShape, row)
			t.Logf("%-58s | prod=%.2f%% (want %.2f%%) | unsetPreview=%.2f%% (want %.2f%%)",
				row.Scenario, prodPct, wantProd, prevPct, wantPrev)
			if math.Abs(prodPct-wantProd) > 1.5 {
				t.Fatalf("6B-unset Enterprise Prod vs unset Preview failed: prod=%.2f%% (want %.2f%%; must not invert to 44%%)",
					prodPct, wantProd)
			}
		}

		// 6C: Paying vs Free share under 50:1 active-account skew.
		// 1 Enterprise (500) + 2 Pro (350 each) vs 150 unset Free accounts (default 150 each).
		{
			clk := sim.NewSimClock(baseTime)
			nowMS := clk.NowMS()
			sc := newScopeControl()
			hub := NewReadyHub(clk, 0, 4)
			hub.SetPriorityResolvers(sc.ResolvePriority, sc.ResolveScopePriority)

			const freeAccounts = 150
			entL1 := testHierPtr(1, 1, 1, 1, 1).Scope.L1
			pro1L1 := testHierPtr(2, 1, 1, 1, 1).Scope.L1
			pro2L1 := testHierPtr(3, 1, 1, 1, 1).Scope.L1
			sc.ApplySetPriority(queue.ScopeLevelL1, entL1, queue.PointerKey{}, queue.PriorityAccountEnterprise, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL1, pro1L1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
			sc.ApplySetPriority(queue.ScopeLevelL1, pro2L1, queue.PointerKey{}, queue.PriorityAccountPro, 1, true)
			// Intentionally leave all 150 Free accounts (L1=4..153) unset to verify default PriorityAccountFree (150).

			for l1 := uint32(1); l1 <= 3+freeAccounts; l1++ {
				hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: testHierPtr(l1, 1, 1, 1, 1), MinAtMS: nowMS - 10, Count: 1})
			}

			entW, proW, freeW, totW := 0, 0, 0, 0
			for range samplePicks {
				seq := hub.SelectSeq()
				p, _, _, _, ok := hub.SelectNext(nowMS, 0)
				if !ok {
					t.Fatal("SelectNext returned ok=false")
				}
				if seq%queue.EarliestDuePickInterval == 0 {
					continue
				}
				totW++
				switch p.Scope.L1 {
				case entL1:
					entW++
				case pro1L1, pro2L1:
					proW++
				default:
					freeW++
				}
			}
			hub.Close()

			payingPct := (float64(entW+proW) / float64(totW)) * 100
			entPct := (float64(entW) / float64(totW)) * 100
			freeAvgPct := ((float64(freeW) / float64(freeAccounts)) / float64(totW)) * 100
			payingWeight := float64(queue.PriorityAccountEnterprise + 2*queue.PriorityAccountPro)
			totalWeight := payingWeight + float64(freeAccounts)*float64(queue.PriorityAccountFree)
			wantPaying := (payingWeight / totalWeight) * 100
			wantEnt := (float64(queue.PriorityAccountEnterprise) / totalWeight) * 100
			row := fairnessProdShapeRow{
				Scenario:           "6C: 50:1 skew (1 Ent + 2 Pro vs 150 unset Free accounts)",
				PrimaryMetricLabel: "payingCombinedPct",
				MeasuredPct:        payingPct,
				ExpectedPct:        wantPaying,
				SecondaryLabel:     "entWeightedPct",
				SecondaryPct:       entPct,
				SecondaryExpected:  wantEnt,
			}
			report.Model6ProdShape = append(report.Model6ProdShape, row)
			t.Logf("%-58s | paying=%.2f%% (want %.2f%%) | ent=%.2f%% (%.1fx avg free=%.3f%%)",
				row.Scenario, payingPct, wantPaying, entPct, entPct/math.Max(freeAvgPct, 1e-9), freeAvgPct)
			if math.Abs(payingPct-wantPaying) > 1.5 || math.Abs(entPct-wantEnt) > 1.0 {
				t.Fatalf("6C 50:1 skew failed: paying=%.2f%% (want %.2f%%) ent=%.2f%% (want %.2f%%)",
					payingPct, wantPaying, entPct, wantEnt)
			}
		}
	})

	if outPath := os.Getenv("READYHUB_FAIRNESS_JSON"); outPath != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatalf("marshal fairness report: %v", err)
		}
		if err := os.WriteFile(outPath, raw, 0o644); err != nil {
			t.Fatalf("write fairness report: %v", err)
		}
	}
}
