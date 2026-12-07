package raftcoord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/internal/storemetrics"
)

const (
	defaultVoterReplaceAfter         = 5 * time.Minute
	defaultVoterReplaceCheckInterval = 5 * time.Second
	defaultVoterDeadAfter            = 10 * time.Second
	defaultVoterReplaceTimeout       = 30 * time.Second
	maxVoterReplaceSettleCooldown    = 10 * time.Second
)

// AutoVoterReplaceDebug is a read-only snapshot of the coordinator's automatic
// leader-driven dead-voter replacement and 2-voter quorum recovery state.
type AutoVoterReplaceDebug struct {
	Enabled             bool             `json:"enabled"`
	VoterReplaceAfterMS int64            `json:"voter_replace_after_ms,omitempty"`
	VoterDeadAfterMS    int64            `json:"voter_dead_after_ms,omitempty"`
	LastVoterReplaceAt  int64            `json:"last_voter_replace_at,omitempty"`
	LastVoterReplaceErr string           `json:"last_voter_replace_err,omitempty"`
	// TrackedDeadVoters maps each currently tracked dead voter ID to how long
	// (in milliseconds) it has been continuously unresponsive.
	TrackedDeadVoters   map[string]int64 `json:"tracked_dead_voters,omitempty"`
	AutoReplacementsOK  int64            `json:"auto_replacements_ok"`
	AutoReplacementsErr int64            `json:"auto_replacements_err"`
}

type autoVoterReplaceState struct {
	enabled       bool
	replaceAfter  time.Duration
	checkInterval time.Duration
	deadAfter     time.Duration
	settleAfter   time.Duration

	trackedLeaderTerm uint64
	voterDeadSince    map[string]time.Duration
	candCooldown      time.Duration
	candCooldownUntil map[string]time.Duration
	lastReplaceMono   time.Duration
	hasReplaced       bool

	lastVoterReplaceAt  int64
	lastVoterReplaceErr string
	autoReplacementsOK  int64
	autoReplacementsErr int64

	warnLimiter storemetrics.WarnLimiter
}

type nonvoterCandidate struct {
	id            string
	raftAddr      string
	appAddr       string
	az            string
	missingAZ     bool
	matchesDeadAZ bool
	matched       uint64
}

func (c *RaftCoordinator) initAutoVoterReplace() {
	enabled := !c.cfg.DisableAutoVoterReplace && c.cfg.VoterReplaceAfter >= 0
	replaceAfter := c.cfg.VoterReplaceAfter
	if replaceAfter == 0 {
		replaceAfter = defaultVoterReplaceAfter
	}
	checkInterval := c.cfg.VoterReplaceCheckInterval
	if checkInterval <= 0 {
		checkInterval = defaultVoterReplaceCheckInterval
	}
	deadAfter := c.cfg.VoterDeadAfter
	if deadAfter <= 0 {
		deadAfter = defaultVoterDeadAfter
	}
	settleAfter := min(replaceAfter/4, maxVoterReplaceSettleCooldown)
	if settleAfter < checkInterval {
		settleAfter = min(checkInterval, maxVoterReplaceSettleCooldown)
	}
	candCooldown := min(replaceAfter, defaultVoterReplaceTimeout)
	if minCooldown := 3 * checkInterval; candCooldown < minCooldown {
		candCooldown = min(minCooldown, defaultVoterReplaceTimeout)
	}

	c.autoReplace = autoVoterReplaceState{
		enabled:           enabled,
		replaceAfter:      replaceAfter,
		checkInterval:     checkInterval,
		deadAfter:         deadAfter,
		settleAfter:       settleAfter,
		candCooldown:      candCooldown,
		voterDeadSince:    map[string]time.Duration{},
		candCooldownUntil: map[string]time.Duration{},
	}
}

func (c *RaftCoordinator) voterReplaceTimeout() time.Duration {
	if c.cfg.ApplyTimeout > 0 {
		return c.cfg.ApplyTimeout
	}
	return defaultVoterReplaceTimeout
}

func (c *RaftCoordinator) resetAutoVoterReplaceTracking() {
	c.autoReplaceMu.Lock()
	c.autoReplace.trackedLeaderTerm = 0
	clear(c.autoReplace.voterDeadSince)
	clear(c.autoReplace.candCooldownUntil)
	c.autoReplace.hasReplaced = false
	c.autoReplace.lastReplaceMono = 0
	c.autoReplaceMu.Unlock()
}

func (c *RaftCoordinator) triggerAutoVoterReplace() {
	if c == nil || c.autoReplaceWake == nil {
		return
	}
	select {
	case c.autoReplaceWake <- struct{}{}:
	default:
	}
}

// AutoVoterReplaceDebug returns a read-only snapshot of automatic dead-voter
// replacement state and counters for diagnostics endpoints (such as /debug/raft).
func (c *RaftCoordinator) AutoVoterReplaceDebug() AutoVoterReplaceDebug {
	if c == nil {
		return AutoVoterReplaceDebug{}
	}
	var nowMono time.Duration
	if c.clock != nil {
		nowMono = c.clock.MonoNow()
	}

	c.autoReplaceMu.Lock()
	defer c.autoReplaceMu.Unlock()

	out := AutoVoterReplaceDebug{
		Enabled:             c.autoReplace.enabled,
		LastVoterReplaceAt:  c.autoReplace.lastVoterReplaceAt,
		LastVoterReplaceErr: c.autoReplace.lastVoterReplaceErr,
		AutoReplacementsOK:  c.autoReplace.autoReplacementsOK,
		AutoReplacementsErr: c.autoReplace.autoReplacementsErr,
	}
	if c.autoReplace.enabled {
		out.VoterReplaceAfterMS = c.autoReplace.replaceAfter.Milliseconds()
		out.VoterDeadAfterMS = c.autoReplace.deadAfter.Milliseconds()
	}
	if len(c.autoReplace.voterDeadSince) > 0 {
		out.TrackedDeadVoters = make(map[string]int64, len(c.autoReplace.voterDeadSince))
		for id, since := range c.autoReplace.voterDeadSince {
			var elapsed int64
			if nowMono > since {
				elapsed = (nowMono - since).Milliseconds()
			}
			out.TrackedDeadVoters[id] = elapsed
		}
	}
	return out
}

func (c *RaftCoordinator) voterAutoReplaceLoop() {
	defer c.bgWG.Done()
	c.autoReplaceMu.Lock()
	interval := c.autoReplace.checkInterval
	c.autoReplaceMu.Unlock()
	if interval <= 0 {
		interval = defaultVoterReplaceCheckInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.checkAutoVoterReplace()
		case <-c.autoReplaceWake:
			c.checkAutoVoterReplace()
		}
	}
}

func (c *RaftCoordinator) checkAutoVoterReplace() {
	if c.ctx.Err() != nil {
		return
	}

	// Atomically capture leader term, leadership start time, and heartbeat reports.
	c.leaderMu.Lock()
	term, active := c.activeLeaderTerm()
	if !active || c.leases == nil {
		c.leaderMu.Unlock()
		c.resetAutoVoterReplaceTracking()
		return
	}
	leaderSince := c.leaderSinceMono
	snap := c.leases.Snapshot()
	c.leaderMu.Unlock()
	if !snap.IsLeader {
		c.resetAutoVoterReplaceTracking()
		return
	}

	nowMono := c.clock.MonoNow()

	c.autoReplaceMu.Lock()
	if !c.autoReplace.enabled {
		c.autoReplaceMu.Unlock()
		return
	}
	if c.autoReplace.trackedLeaderTerm != term {
		// Always reset dead-voter timers and candidate cooldowns on a new
		// leadership term so a newly elected leader waits a full
		// VoterReplaceAfter window before replacing any voter.
		c.autoReplace.trackedLeaderTerm = term
		clear(c.autoReplace.voterDeadSince)
		clear(c.autoReplace.candCooldownUntil)
		c.autoReplace.hasReplaced = false
		c.autoReplace.lastReplaceMono = 0
	}
	replaceAfter := c.autoReplace.replaceAfter
	deadAfter := c.autoReplace.deadAfter
	settleAfter := c.autoReplace.settleAfter
	inCooldown := c.autoReplace.hasReplaced && nowMono-c.autoReplace.lastReplaceMono < settleAfter
	c.autoReplaceMu.Unlock()

	cfg, err := c.Configuration()
	if err != nil {
		return
	}
	var voters, nonvoters []raft.Server
	for _, s := range cfg.Servers {
		if s.Suffrage == raft.Voter {
			voters = append(voters, s)
		} else {
			nonvoters = append(nonvoters, s)
		}
	}

	// Single-node clusters never auto-replace or auto-promote.
	if len(voters) < 2 {
		c.autoReplaceMu.Lock()
		clear(c.autoReplace.voterDeadSince)
		c.autoReplaceMu.Unlock()
		return
	}

	tbl := c.Table()
	reports := snap.Reports

	// Idempotently reconcile Table.Nodes[id].Voter for any active Raft voter
	// whose routing table row still reports Voter=false (for example after a
	// transient Propose failure during promotion or pre-registration promotion).
	if tbl != nil && tbl.Version > 0 {
		reconciled := false
		for _, v := range voters {
			id := string(v.ID)
			row, ok := tbl.Nodes[id]
			if !ok || row.Removed || row.Voter || row.BootID == "" {
				continue
			}
			if !c.isLeaderForTerm(term) {
				return
			}
			syncCtx, cancel := context.WithTimeout(c.ctx, defaultApplyTimeout)
			c.syncPromotedVoterMetadata(syncCtx, term, id)
			cancel()
			reconciled = true
		}
		if reconciled {
			tbl = c.Table()
		}
	}

	// Prune Raft non-voters that were explicitly removed from the cluster
	// routing table (e.g., via scale-down `clusterctl remove`) so the leader
	// stops replicating Raft RPCs to terminated non-voter IPs forever.
	if pruned := c.pruneRemovedNonvoters(term, nonvoters, tbl); pruned {
		return
	}

	// Degraded 2-voter quorum recovery (e.g., after discover.go evicted a dead
	// voter on Raft address reuse or after an interrupted replacement): promote
	// a healthy, caught-up non-voter back to 3 voters immediately.
	if len(voters) == 2 {
		c.autoReplaceMu.Lock()
		clear(c.autoReplace.voterDeadSince)
		c.autoReplaceMu.Unlock()
		if inCooldown {
			return
		}
		cands := c.selectReplacementNonvoters("", voters, nonvoters, tbl, reports, nowMono, deadAfter)
		cand, ok := c.pickReplacementCandidate(cands, nowMono)
		if !ok {
			return
		}
		c.executeAutoPromoteDegradedQuorum(term, cand, cands)
		return
	}

	// Update per-voter dead timers for non-leader voters.
	voterSet := make(map[string]struct{}, len(voters))
	type deadVoterCandidate struct {
		id      string
		deadFor time.Duration
		since   time.Duration
	}
	var eligible []deadVoterCandidate

	c.autoReplaceMu.Lock()
	if c.autoReplace.trackedLeaderTerm != term {
		c.autoReplaceMu.Unlock()
		return
	}
	for _, v := range voters {
		id := string(v.ID)
		voterSet[id] = struct{}{}
		if id == c.cfg.ID {
			delete(c.autoReplace.voterDeadSince, id)
			continue
		}

		tableMarkedDead := false
		if tbl != nil {
			if row, ok := tbl.Nodes[id]; ok && (row.Removed || row.Drain) {
				tableMarkedDead = true
			}
		}

		live, hasReport := isNodeReportLive(id, nowMono, tbl, reports, deadAfter)
		var isDead bool
		switch {
		case tableMarkedDead:
			isDead = true
		case live:
			isDead = false
		case hasReport:
			isDead = true
		default:
			isDead = nowMono-leaderSince > deadAfter
		}

		if !isDead {
			delete(c.autoReplace.voterDeadSince, id)
			continue
		}
		since, tracked := c.autoReplace.voterDeadSince[id]
		if !tracked {
			since = nowMono
			c.autoReplace.voterDeadSince[id] = since
		}
		if nowMono-since >= replaceAfter {
			eligible = append(eligible, deadVoterCandidate{
				id:      id,
				deadFor: nowMono - since,
				since:   since,
			})
		}
	}
	for id := range c.autoReplace.voterDeadSince {
		if _, exists := voterSet[id]; !exists {
			delete(c.autoReplace.voterDeadSince, id)
		}
	}
	c.autoReplaceMu.Unlock()

	if len(eligible) == 0 || inCooldown {
		return
	}

	// Deterministic ordering: longest-dead voter first, tie-break by lexical ID.
	slices.SortFunc(eligible, func(a, b deadVoterCandidate) int {
		if c := cmp.Compare(a.since, b.since); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	dead := eligible[0]
	cands := c.selectReplacementNonvoters(dead.id, voters, nonvoters, tbl, reports, nowMono, deadAfter)
	cand, ok := c.pickReplacementCandidate(cands, nowMono)
	if !ok {
		noCandErr := fmt.Errorf("no healthy non-voter available to replace dead voter %q", dead.id)
		if shouldLog, consecutive, suppressed := c.autoReplace.warnLimiter.Fail(nowMono, c.clock.Now(), noCandErr); shouldLog {
			slog.Warn("raftcoord: dead voter eligible for replacement but no healthy non-voter available; keeping current voter set intact",
				"node_id", c.cfg.ID,
				"dead_voter", dead.id,
				"dead_for", dead.deadFor.String(),
				"voters", len(voters),
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
		return
	}

	c.executeAutoReplaceVoter(term, dead.id, dead.deadFor, nodeAZ(dead.id, tbl), cand, cands)
}

func (c *RaftCoordinator) pruneRemovedNonvoters(term uint64, nonvoters []raft.Server, tbl *cluster.Table) bool {
	if tbl == nil || len(nonvoters) == 0 {
		return false
	}
	hasRemoved := false
	for _, nv := range nonvoters {
		id := string(nv.ID)
		if id == c.cfg.ID {
			continue
		}
		if row, ok := tbl.Nodes[id]; ok && row.Removed {
			hasRemoved = true
			break
		}
	}
	if !hasRemoved {
		return false
	}

	if err := c.acquireVoterOp(c.ctx); err != nil {
		return false
	}
	defer c.releaseVoterOp()
	if c.ctx.Err() != nil || !c.isLeaderForTerm(term) {
		return false
	}
	cfg, err := c.Configuration()
	if err != nil {
		return false
	}
	tbl = c.Table()
	if tbl == nil {
		return false
	}

	pruned := false
	for _, srv := range cfg.Servers {
		if srv.Suffrage != raft.Nonvoter {
			continue
		}
		id := string(srv.ID)
		if id == c.cfg.ID {
			continue
		}
		row, ok := tbl.Nodes[id]
		if !ok || !row.Removed {
			continue
		}
		if !c.isLeaderForTerm(term) {
			return pruned
		}
		rmCtx, cancel := context.WithTimeout(c.ctx, c.voterReplaceTimeout())
		_, err := c.removeServerLocked(rmCtx, id, 0)
		cancel()
		if err != nil {
			if shouldLog, consecutive, suppressed := c.autoReplace.warnLimiter.Fail(c.clock.MonoNow(), c.clock.Now(), err); shouldLog {
				slog.Warn("raftcoord: failed to prune removed non-voter from Raft configuration",
					"node_id", c.cfg.ID,
					"removed_nonvoter", id,
					"err", err,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
			continue
		}
		pruned = true
		slog.Info("raftcoord: pruned removed non-voter from Raft configuration",
			"node_id", c.cfg.ID,
			"removed_nonvoter", id,
		)
	}
	return pruned
}

func (c *RaftCoordinator) executeAutoReplaceVoter(term uint64, deadID string, deadFor time.Duration, deadAZ string, cand nonvoterCandidate, cands []nonvoterCandidate) {
	if !c.isLeaderForTerm(term) {
		return
	}

	slog.Warn("raftcoord: initiating automatic dead-voter replacement",
		"node_id", c.cfg.ID,
		"old_voter", deadID,
		"new_voter", cand.id,
		"old_az", deadAZ,
		"new_az", cand.az,
		"dead_for", deadFor.String(),
	)

	replaceCtx, cancel := context.WithTimeout(c.ctx, c.voterReplaceTimeout())
	defer cancel()

	err := c.ReplaceVoter(replaceCtx, deadID, cand.id, cand.raftAddr, cand.appAddr)
	if err != nil {
		c.recordAutoReplaceFailure(err, "replace_voter", deadID, cand.id)
		if c.isLeaderForTerm(term) && c.hasUncooledCandidate(cands, c.clock.MonoNow()) {
			c.triggerAutoVoterReplace()
		}
		return
	}

	c.autoReplaceMu.Lock()
	delete(c.autoReplace.voterDeadSince, deadID)
	delete(c.autoReplace.candCooldownUntil, cand.id)
	c.autoReplace.autoReplacementsOK++
	c.autoReplace.lastVoterReplaceAt = c.clock.NowMS()
	c.autoReplace.lastVoterReplaceErr = ""
	c.autoReplace.lastReplaceMono = c.clock.MonoNow()
	c.autoReplace.hasReplaced = true
	c.autoReplaceMu.Unlock()
	c.autoReplace.warnLimiter.Succeed()

	slog.Info("raftcoord: automatic dead-voter replacement succeeded",
		"node_id", c.cfg.ID,
		"old_voter", deadID,
		"new_voter", cand.id,
		"old_az", deadAZ,
		"new_az", cand.az,
		"dead_for", deadFor.String(),
	)
}

func (c *RaftCoordinator) executeAutoPromoteDegradedQuorum(term uint64, cand nonvoterCandidate, cands []nonvoterCandidate) {
	if !c.isLeaderForTerm(term) {
		return
	}

	slog.Warn("raftcoord: promoting healthy caught-up non-voter to restore 3-voter quorum",
		"node_id", c.cfg.ID,
		"new_voter", cand.id,
		"new_az", cand.az,
	)

	promoteCtx, cancel := context.WithTimeout(c.ctx, c.voterReplaceTimeout())
	defer cancel()

	err := c.promoteCaughtUpNonvoter(promoteCtx, term, cand)
	if err != nil {
		c.recordAutoReplaceFailure(err, "restore_quorum", "", cand.id)
		if c.isLeaderForTerm(term) && c.hasUncooledCandidate(cands, c.clock.MonoNow()) {
			c.triggerAutoVoterReplace()
		}
		return
	}

	c.autoReplaceMu.Lock()
	delete(c.autoReplace.candCooldownUntil, cand.id)
	c.autoReplace.autoReplacementsOK++
	c.autoReplace.lastVoterReplaceAt = c.clock.NowMS()
	c.autoReplace.lastVoterReplaceErr = ""
	c.autoReplace.lastReplaceMono = c.clock.MonoNow()
	c.autoReplace.hasReplaced = true
	c.autoReplaceMu.Unlock()
	c.autoReplace.warnLimiter.Succeed()

	slog.Info("raftcoord: promoted non-voter to restore 3-voter quorum",
		"node_id", c.cfg.ID,
		"new_voter", cand.id,
		"new_az", cand.az,
	)
}

func (c *RaftCoordinator) promoteCaughtUpNonvoter(ctx context.Context, term uint64, cand nonvoterCandidate) error {
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	cfg, err := c.Configuration()
	if err != nil {
		return mapRaftErr(err)
	}
	voters := 0
	isNonvoter := false
	for _, srv := range cfg.Servers {
		if srv.Suffrage == raft.Voter {
			voters++
		}
		if string(srv.ID) == cand.id && srv.Suffrage == raft.Nonvoter {
			isNonvoter = true
		}
	}
	if voters != 2 {
		return fmt.Errorf("raftcoord: voter count changed to %d before promotion of %q", voters, cand.id)
	}
	if !isNonvoter {
		return fmt.Errorf("raftcoord: candidate %q is no longer a nonvoter in configuration", cand.id)
	}

	// Reset prior replication progress and commit an idempotent AddNonvoter to
	// obtain a fresh non-zero config index for prevIndex CAS and require fresh
	// replication acknowledgement past cfgIdx before promotion.
	if c.progress != nil {
		c.progress.resetPeer(raft.ServerID(cand.id))
	}
	cfgIdx, err := c.addNonvoterWithAddrIndexLocked(ctx, cand.id, cand.raftAddr, cand.appAddr, 0)
	if err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	voters, err = c.VoterCount()
	if err != nil {
		return mapRaftErr(err)
	}
	if voters != 2 {
		return fmt.Errorf("raftcoord: voter count changed to %d before promotion of %q", voters, cand.id)
	}

	targetIndex := max(cfgIdx, c.raft.CommitIndex())
	if err := c.waitLearnerCaughtUp(ctx, term, cand.id, targetIndex); err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	voters, err = c.VoterCount()
	if err != nil {
		return mapRaftErr(err)
	}
	if voters != 2 {
		return fmt.Errorf("raftcoord: voter count changed to %d before promotion of %q", voters, cand.id)
	}
	if _, err := c.addVoterLocked(ctx, cand.id, cand.raftAddr, cand.appAddr, cfgIdx); err != nil {
		return err
	}
	c.syncPromotedVoterMetadata(ctx, term, cand.id)
	return nil
}

func (c *RaftCoordinator) recordAutoReplaceFailure(err error, action, oldID, newID string) {
	if errors.Is(err, context.Canceled) && c.ctx.Err() != nil {
		return
	}
	nowMono := c.clock.MonoNow()
	c.autoReplaceMu.Lock()
	c.autoReplace.autoReplacementsErr++
	c.autoReplace.lastVoterReplaceErr = err.Error()
	if newID != "" && !errors.Is(err, cluster.ErrNotLeader) && c.autoReplace.candCooldown > 0 {
		if c.autoReplace.candCooldownUntil == nil {
			c.autoReplace.candCooldownUntil = map[string]time.Duration{}
		}
		c.autoReplace.candCooldownUntil[newID] = nowMono + c.autoReplace.candCooldown
	}
	c.autoReplaceMu.Unlock()

	if shouldLog, consecutive, suppressed := c.autoReplace.warnLimiter.Fail(nowMono, c.clock.Now(), err); shouldLog {
		slog.Warn("raftcoord: automatic voter replacement failed",
			"node_id", c.cfg.ID,
			"action", action,
			"old_voter", oldID,
			"new_voter", newID,
			"err", err,
			"consecutive_failures", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (c *RaftCoordinator) pickReplacementCandidate(candidates []nonvoterCandidate, nowMono time.Duration) (nonvoterCandidate, bool) {
	if len(candidates) == 0 {
		return nonvoterCandidate{}, false
	}
	c.autoReplaceMu.Lock()
	defer c.autoReplaceMu.Unlock()

	for id, until := range c.autoReplace.candCooldownUntil {
		if nowMono >= until {
			delete(c.autoReplace.candCooldownUntil, id)
		}
	}
	for _, cand := range candidates {
		if until, cooled := c.autoReplace.candCooldownUntil[cand.id]; !cooled || nowMono >= until {
			return cand, true
		}
	}
	// All candidates are currently in cooldown; fall back to the candidate whose
	// cooldown expires earliest (tie-breaking by ranked order).
	bestIdx := 0
	bestUntil := c.autoReplace.candCooldownUntil[candidates[0].id]
	for i := 1; i < len(candidates); i++ {
		if u := c.autoReplace.candCooldownUntil[candidates[i].id]; u < bestUntil {
			bestUntil = u
			bestIdx = i
		}
	}
	return candidates[bestIdx], true
}

func (c *RaftCoordinator) hasUncooledCandidate(candidates []nonvoterCandidate, nowMono time.Duration) bool {
	if len(candidates) == 0 {
		return false
	}
	c.autoReplaceMu.Lock()
	defer c.autoReplaceMu.Unlock()
	for _, cand := range candidates {
		if until, cooled := c.autoReplace.candCooldownUntil[cand.id]; !cooled || nowMono >= until {
			return true
		}
	}
	return false
}

func (c *RaftCoordinator) selectReplacementNonvoters(
	deadVoterID string,
	voters []raft.Server,
	nonvoters []raft.Server,
	tbl *cluster.Table,
	reports map[string]cluster.NodeReportState,
	nowMono time.Duration,
	deadAfter time.Duration,
) []nonvoterCandidate {
	if len(nonvoters) == 0 {
		return nil
	}

	remainingVoterAZs := make(map[string]bool, len(voters))
	for _, v := range voters {
		id := string(v.ID)
		if id == deadVoterID {
			continue
		}
		if az := nodeAZ(id, tbl); az != "" {
			remainingVoterAZs[az] = true
		}
	}
	deadAZ := nodeAZ(deadVoterID, tbl)

	var candidates []nonvoterCandidate
	for _, s := range nonvoters {
		id := string(s.ID)
		if id == "" || id == deadVoterID || id == c.cfg.ID {
			continue
		}
		raftAddr := string(s.Address)
		if raftAddr == "" {
			continue
		}
		if tbl != nil {
			if row, ok := tbl.Nodes[id]; ok && (row.Degraded || row.Drain || row.Removed) {
				continue
			}
		}
		live, _ := isNodeReportLive(id, nowMono, tbl, reports, deadAfter)
		if !live {
			continue
		}
		appAddr := c.nodeAppAddr(id, tbl)
		if appAddr == "" {
			continue
		}
		az := nodeAZ(id, tbl)
		candidates = append(candidates, nonvoterCandidate{
			id:            id,
			raftAddr:      raftAddr,
			appAddr:       appAddr,
			az:            az,
			missingAZ:     az != "" && !remainingVoterAZs[az],
			matchesDeadAZ: deadAZ != "" && az == deadAZ,
			matched:       c.progress.matchedIndex(s.ID),
		})
	}
	if len(candidates) == 0 {
		return nil
	}

	slices.SortFunc(candidates, func(a, b nonvoterCandidate) int {
		if a.missingAZ != b.missingAZ {
			if a.missingAZ {
				return -1
			}
			return 1
		}
		if a.matchesDeadAZ != b.matchesDeadAZ {
			if a.matchesDeadAZ {
				return -1
			}
			return 1
		}
		if (a.matched > 0) != (b.matched > 0) {
			if a.matched > 0 {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.matched, a.matched); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	return candidates
}

func (c *RaftCoordinator) syncPromotedVoterMetadata(ctx context.Context, term uint64, nodeID string) {
	if !c.isLeaderForTerm(term) {
		return
	}
	tbl := c.Table()
	if tbl == nil || tbl.Version == 0 {
		return
	}
	row, ok := tbl.Nodes[nodeID]
	if !ok || row.Removed || row.Voter || row.BootID == "" {
		return
	}
	updated := row
	updated.Voter = true
	if _, err := c.ProposeForTerm(ctx, term, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: updated,
	}); err != nil {
		slog.Warn("raftcoord: failed to sync promoted voter flag in routing table",
			"node_id", c.cfg.ID,
			"promoted_voter", nodeID,
			"err", err,
		)
	}
}

func (c *RaftCoordinator) nodeAppAddr(id string, tbl *cluster.Table) string {
	if tbl != nil {
		if row, ok := tbl.Nodes[id]; ok && row.Addr != "" {
			return row.Addr
		}
	}
	c.mu.Lock()
	addr := c.addrs[raft.ServerID(id)]
	c.mu.Unlock()
	return addr
}

func nodeAZ(id string, tbl *cluster.Table) string {
	if tbl == nil || id == "" {
		return ""
	}
	if row, ok := tbl.Nodes[id]; ok {
		return row.AZ
	}
	return ""
}

func isNodeReportLive(
	id string,
	nowMono time.Duration,
	tbl *cluster.Table,
	reports map[string]cluster.NodeReportState,
	deadAfter time.Duration,
) (live bool, hasReport bool) {
	rep, ok := reports[id]
	if !ok {
		return false, false
	}
	if tbl != nil {
		if row, hasRow := tbl.Nodes[id]; hasRow && row.BootID != "" && rep.Report.BootID != row.BootID {
			return false, false
		}
	}
	if nowMono < rep.ReceivedMono {
		return true, true
	}
	return nowMono-rep.ReceivedMono <= deadAfter, true
}
