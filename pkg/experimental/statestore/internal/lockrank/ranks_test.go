//go:build lockrank

package lockrank

import "testing"

func TestRuntimeBandsValidOrder(t *testing.T) {
	var (
		kvSweep      Mutex[KVSweep]
		rtReclaim    Mutex[RuntimeReclaim]
		rtApply      Mutex[RuntimeApply]
		kvQueue      Mutex[KVQueue]
		qColdGate    Mutex[QueueColdGate]
		qOrder       Mutex[QueueOrder]
		rtStage      RWMutex[RuntimeStage]
		qCold        Mutex[QueueCold]
		qTombLeaf    RWMutex[QueueTombLeaf]
		qReadyBudget Mutex[QueueReadyBudget]
		qReady       Mutex[QueueReady]
		qProv        Mutex[QueueProv]
		rtAppState   Mutex[RuntimeApplyState]
		rtComWait    Mutex[RuntimeCommitWait]
		rtUnfence    Mutex[RuntimeUnfence]
		rtHook       RWMutex[RuntimeHook]
		rtWaiter     RWMutex[RuntimeWaiter]
		rtTail       RWMutex[RuntimeTail]
		rtSnapPins   Mutex[RuntimeSnapPins]
	)

	// Band 1 sits below KVSweep and above both KV and Queue engine locks.
	kvSweep.Lock()
	rtReclaim.Lock()
	rtApply.Lock()
	kvQueue.Lock()
	qColdGate.Lock()
	qOrder.Lock()
	// Band 2 sits inside both engines (below KVQueue and QueueOrder) and above QueueCold.
	rtStage.RLock()
	qCold.Lock()
	qTombLeaf.RLock()
	qReadyBudget.Lock()
	qReady.Lock()
	qProv.Lock()
	// Band 3 sits strictly below all engine and cold locks (including QueueTombLeaf, QueueReady, and QueueProv).
	rtAppState.Lock()
	rtComWait.Lock()
	rtUnfence.Lock()
	rtHook.RLock()
	rtWaiter.RLock()
	rtTail.RLock()
	rtSnapPins.Lock()

	rtSnapPins.Unlock()
	rtTail.RUnlock()
	rtWaiter.RUnlock()
	rtHook.RUnlock()
	rtUnfence.Unlock()
	rtComWait.Unlock()
	rtAppState.Unlock()
	qProv.Unlock()
	qReady.Unlock()
	qReadyBudget.Unlock()
	qTombLeaf.RUnlock()
	qCold.Unlock()
	rtStage.RUnlock()
	qOrder.Unlock()
	qColdGate.Unlock()
	kvQueue.Unlock()
	rtApply.Unlock()
	rtReclaim.Unlock()
	kvSweep.Unlock()
}

func TestRuntimeBandsInvertedOrderPanics(t *testing.T) {
	t.Run("RuntimeApply_before_RuntimeReclaim", func(t *testing.T) {
		var rtReclaim Mutex[RuntimeReclaim]
		var rtApply Mutex[RuntimeApply]
		rtApply.Lock()
		defer rtApply.Unlock()
		mustPanic(t, rtReclaim.Lock, "lock order", "RuntimeReclaim", "RuntimeApply")
	})

	t.Run("RuntimeReclaim_before_KVSweep", func(t *testing.T) {
		var kvSweep Mutex[KVSweep]
		var rtReclaim Mutex[RuntimeReclaim]
		rtReclaim.Lock()
		defer rtReclaim.Unlock()
		mustPanic(t, kvSweep.Lock, "lock order", "KVSweep", "RuntimeReclaim")
	})

	t.Run("KVCommit_before_RuntimeApply", func(t *testing.T) {
		var rtApply Mutex[RuntimeApply]
		var kvCommit Mutex[KVCommit]
		kvCommit.Lock()
		defer kvCommit.Unlock()
		mustPanic(t, rtApply.Lock, "lock order", "RuntimeApply", "KVCommit")
	})

	t.Run("QueueCommit_before_RuntimeApply", func(t *testing.T) {
		var rtApply Mutex[RuntimeApply]
		var qCommit Mutex[QueueCommit]
		qCommit.Lock()
		defer qCommit.Unlock()
		mustPanic(t, rtApply.Lock, "lock order", "RuntimeApply", "QueueCommit")
	})

	t.Run("RuntimeStage_before_KVQueue", func(t *testing.T) {
		var kvQueue Mutex[KVQueue]
		var rtStage RWMutex[RuntimeStage]
		rtStage.Lock()
		defer rtStage.Unlock()
		mustPanic(t, kvQueue.Lock, "lock order", "KVQueue", "RuntimeStage")
	})

	t.Run("RuntimeStage_before_QueueOrder", func(t *testing.T) {
		var qOrder Mutex[QueueOrder]
		var rtStage RWMutex[RuntimeStage]
		rtStage.Lock()
		defer rtStage.Unlock()
		mustPanic(t, qOrder.Lock, "lock order", "QueueOrder", "RuntimeStage")
	})

	t.Run("QueueCold_before_RuntimeStage", func(t *testing.T) {
		var rtStage RWMutex[RuntimeStage]
		var qCold Mutex[QueueCold]
		qCold.Lock()
		defer qCold.Unlock()
		mustPanic(t, rtStage.Lock, "lock order", "RuntimeStage", "QueueCold")
	})

	t.Run("QueueReadyBudget_after_QueueReady", func(t *testing.T) {
		var qReadyBudget Mutex[QueueReadyBudget]
		var qReady Mutex[QueueReady]
		qReady.Lock()
		defer qReady.Unlock()
		mustPanic(t, qReadyBudget.Lock, "lock order", "QueueReadyBudget", "QueueReady")
	})

	t.Run("RuntimeApplyState_before_QueueReady", func(t *testing.T) {
		var qReady Mutex[QueueReady]
		var rtAppState Mutex[RuntimeApplyState]
		rtAppState.Lock()
		defer rtAppState.Unlock()
		mustPanic(t, qReady.Lock, "lock order", "QueueReady", "RuntimeApplyState")
	})

	t.Run("QueueStripe_after_QueueProv", func(t *testing.T) {
		var qStripe Mutex[QueueStripe]
		var qProv Mutex[QueueProv]
		qProv.Lock()
		defer qProv.Unlock()
		mustPanic(t, qStripe.Lock, "lock order", "QueueStripe", "QueueProv")
	})

	t.Run("QueueInProg_after_QueueProv", func(t *testing.T) {
		var qInProg Mutex[QueueInProg]
		var qProv Mutex[QueueProv]
		qProv.Lock()
		defer qProv.Unlock()
		mustPanic(t, qInProg.Lock, "lock order", "QueueInProg", "QueueProv")
	})

	t.Run("RuntimeApplyState_before_QueueTombLeaf", func(t *testing.T) {
		var qTomb RWMutex[QueueTombLeaf]
		var rtAppState Mutex[RuntimeApplyState]
		rtAppState.Lock()
		defer rtAppState.Unlock()
		mustPanic(t, qTomb.RLock, "lock order", "QueueTombLeaf", "RuntimeApplyState")
	})

	t.Run("RuntimeUnfence_before_RuntimeCommitWait", func(t *testing.T) {
		var rtComWait Mutex[RuntimeCommitWait]
		var rtUnfence Mutex[RuntimeUnfence]
		rtUnfence.Lock()
		defer rtUnfence.Unlock()
		mustPanic(t, rtComWait.Lock, "lock order", "RuntimeCommitWait", "RuntimeUnfence")
	})

	t.Run("RuntimeSnapPins_before_RuntimeTail", func(t *testing.T) {
		var rtTail RWMutex[RuntimeTail]
		var rtSnapPins Mutex[RuntimeSnapPins]
		rtSnapPins.Lock()
		defer rtSnapPins.Unlock()
		mustPanic(t, rtTail.RLock, "lock order", "RuntimeTail", "RuntimeSnapPins")
	})
}
