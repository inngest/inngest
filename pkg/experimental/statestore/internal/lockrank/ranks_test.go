//go:build lockrank

package lockrank

import "testing"

func TestRuntimeBandsValidOrder(t *testing.T) {
	var (
		qPoolInit    Mutex[QueuePoolInit]
		kvSweep      Mutex[KVSweep]
		qgPartStage  Mutex[QueueGroupPartStage]
		rtReclaim    Mutex[RuntimeReclaim]
		rtApply      Mutex[RuntimeApply]
		qgSnapImport RWMutex[QueueGroupSnapImport]
		qgPartGC     Mutex[QueueGroupPartGC]
		kvQueue      Mutex[KVQueue]
		qColdGate    Mutex[QueueColdGate]
		qOrder       Mutex[QueueOrder]
		qgStageOrder Mutex[QueueGroupStageOrder]
		rtStage      RWMutex[RuntimeStage]
		qgCtrlApply  Mutex[QueueGroupControlApply]
		qgOutbox     Mutex[QueueGroupOutbox]
		qCold        Mutex[QueueCold]
		qTombLeaf    RWMutex[QueueTombLeaf]
		qReadyBudget Mutex[QueueReadyBudget]
		qReady       Mutex[QueueReady]
		qProv        Mutex[QueueProv]
		qArenaBudget Mutex[QueueArenaBudget]
		qArena       Mutex[QueueArena]
		csWrite      Mutex[ColdStoreWrite]
		csMeta       Mutex[ColdStoreMeta]
		clWrite      Mutex[ColdLogWrite]
		clMeta       Mutex[ColdLogMeta]
		clIO         Mutex[ColdLogIO]
		clReadPool   Mutex[ColdLogReadPool]
		rtAppState   Mutex[RuntimeApplyState]
		rtComWait    Mutex[RuntimeCommitWait]
		rtUnfence    Mutex[RuntimeUnfence]
		rtHook       RWMutex[RuntimeHook]
		rtWaiter     RWMutex[RuntimeWaiter]
		rtTail       RWMutex[RuntimeTail]
		rtSnapPins   Mutex[RuntimeSnapPins]
	)

	// Band 1 sits below QueuePoolInit/KVSweep/QueueGroupPartStage and above both KV and Queue engine locks.
	qPoolInit.Lock()
	kvSweep.Lock()
	qgPartStage.Lock()
	rtReclaim.Lock()
	rtApply.Lock()
	qgSnapImport.RLock()
	qgPartGC.Lock()
	kvQueue.Lock()
	qColdGate.Lock()
	qOrder.Lock()
	qgStageOrder.Lock()
	// Band 2 sits inside both engines (below KVQueue and QueueOrder) and above QueueCold.
	rtStage.RLock()
	qgCtrlApply.Lock()
	qgOutbox.Lock()
	qCold.Lock()
	qTombLeaf.RLock()
	qReadyBudget.Lock()
	qReady.Lock()
	qProv.Lock()
	qArenaBudget.Lock()
	qArena.Lock()
	csWrite.Lock()
	csMeta.Lock()
	clWrite.Lock()
	clMeta.Lock()
	clIO.Lock()
	clReadPool.Lock()
	// Band 3 sits strictly below all engine and cold locks (including QueueTombLeaf, QueueReady, QueueProv, and ColdLogReadPool).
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
	clReadPool.Unlock()
	clIO.Unlock()
	clMeta.Unlock()
	clWrite.Unlock()
	csMeta.Unlock()
	csWrite.Unlock()
	qArena.Unlock()
	qArenaBudget.Unlock()
	qProv.Unlock()
	qReady.Unlock()
	qReadyBudget.Unlock()
	qTombLeaf.RUnlock()
	qCold.Unlock()
	qgOutbox.Unlock()
	qgCtrlApply.Unlock()
	rtStage.RUnlock()
	qgStageOrder.Unlock()
	qOrder.Unlock()
	qColdGate.Unlock()
	kvQueue.Unlock()
	qgPartGC.Unlock()
	qgSnapImport.RUnlock()
	rtApply.Unlock()
	rtReclaim.Unlock()
	qgPartStage.Unlock()
	kvSweep.Unlock()
	qPoolInit.Unlock()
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

	t.Run("ColdLogIO_before_ColdLogMeta", func(t *testing.T) {
		var clMeta Mutex[ColdLogMeta]
		var clIO Mutex[ColdLogIO]
		clIO.Lock()
		defer clIO.Unlock()
		mustPanic(t, clMeta.Lock, "lock order", "ColdLogMeta", "ColdLogIO")
	})

	t.Run("ColdLogMeta_before_ColdLogWrite", func(t *testing.T) {
		var clWrite Mutex[ColdLogWrite]
		var clMeta Mutex[ColdLogMeta]
		clMeta.Lock()
		defer clMeta.Unlock()
		mustPanic(t, clWrite.Lock, "lock order", "ColdLogWrite", "ColdLogMeta")
	})

	t.Run("ColdLogWrite_before_ColdStoreMeta", func(t *testing.T) {
		var csMeta Mutex[ColdStoreMeta]
		var clWrite Mutex[ColdLogWrite]
		clWrite.Lock()
		defer clWrite.Unlock()
		mustPanic(t, csMeta.Lock, "lock order", "ColdStoreMeta", "ColdLogWrite")
	})

	t.Run("RuntimeApplyState_before_ColdLogReadPool", func(t *testing.T) {
		var clReadPool Mutex[ColdLogReadPool]
		var rtAppState Mutex[RuntimeApplyState]
		rtAppState.Lock()
		defer rtAppState.Unlock()
		mustPanic(t, clReadPool.Lock, "lock order", "ColdLogReadPool", "RuntimeApplyState")
	})

	t.Run("QueueArena_before_QueueArenaBudget", func(t *testing.T) {
		var qArenaBudget Mutex[QueueArenaBudget]
		var qArena Mutex[QueueArena]
		qArena.Lock()
		defer qArena.Unlock()
		mustPanic(t, qArenaBudget.Lock, "lock order", "QueueArenaBudget", "QueueArena")
	})

	t.Run("RuntimeApply_before_QueueGroupPartStage", func(t *testing.T) {
		var qgPartStage Mutex[QueueGroupPartStage]
		var rtApply Mutex[RuntimeApply]
		rtApply.Lock()
		defer rtApply.Unlock()
		mustPanic(t, qgPartStage.Lock, "lock order", "QueueGroupPartStage", "RuntimeApply")
	})

	t.Run("QueueGroupOutbox_before_RuntimeStage", func(t *testing.T) {
		var rtStage RWMutex[RuntimeStage]
		var qgOutbox Mutex[QueueGroupOutbox]
		qgOutbox.Lock()
		defer qgOutbox.Unlock()
		mustPanic(t, rtStage.Lock, "lock order", "RuntimeStage", "QueueGroupOutbox")
	})

	t.Run("QueueGroupPartGC_before_QueueGroupSnapImport", func(t *testing.T) {
		var qgSnapImport RWMutex[QueueGroupSnapImport]
		var qgPartGC Mutex[QueueGroupPartGC]
		qgPartGC.Lock()
		defer qgPartGC.Unlock()
		mustPanic(t, qgSnapImport.RLock, "lock order", "QueueGroupSnapImport", "QueueGroupPartGC")
	})

	t.Run("ColdStoreWrite_before_QueueGroupPartGC", func(t *testing.T) {
		var qgPartGC Mutex[QueueGroupPartGC]
		var csWrite Mutex[ColdStoreWrite]
		csWrite.Lock()
		defer csWrite.Unlock()
		mustPanic(t, qgPartGC.Lock, "lock order", "QueueGroupPartGC", "ColdStoreWrite")
	})
}
