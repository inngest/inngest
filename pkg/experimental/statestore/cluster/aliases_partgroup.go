package cluster

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
)

// Thin package-internal aliases to cluster/partgroup avoiding churn in
// root cluster/ tests and legacy single-shard wrappers (KVShard, IdemStore).
const (
	maxPartSnapReadSessions      = partgroup.MaxSnapReadSessions
	partSnapSessionIdleTTL       = partgroup.SnapSessionIdleTTL
	defaultKVReclaimFlushTimeout = partgroup.DefaultReclaimFlushTimeout

	partControlTag    = partgroup.ControlTag
	partOpInit        = partgroup.OpInit
	partOpSnapInstall = partgroup.OpSnapInstall
	partOpFreeze      = partgroup.OpFreeze
	partOpUnfreeze    = partgroup.OpUnfreeze
	partOpActivate    = partgroup.OpActivate
	partOpReclaim     = partgroup.OpReclaim

	partApplyQueueCompactMinCap = partgroup.ApplyQueueCompactMinCap
)

type (
	localSyncReplicationHook = partgroup.LocalSyncReplicationHook
	kvRepHookAdapter         = partgroup.RepHookAdapter
	kvLocalSyncHookAdapter   = partgroup.LocalSyncHookAdapter
	kvReadWaiterAdapter      = partgroup.ReadWaiterAdapter

	kvPartReadToken = partgroup.ReadToken
	qPartReadToken  = partgroup.ReadToken

	partGroupRuntime     = partgroup.Runtime
	partControlOp        = partgroup.ControlOp
	partLifecycleState   = partgroup.LifecycleState
	partSnapInstallKey   = partgroup.SnapInstallKey
	partSnapInstallBase  = partgroup.SnapInstallBase
	partSnapReadBase     = partgroup.SnapReadBase
	partSnapCompletedMeta = partgroup.SnapCompletedMeta

	kvGroupSnapManifest   = partgroup.GroupSnapManifest
	kvGroupSnapPartRecord = partgroup.GroupSnapPartRecord
	kvGroupSnapTombstone  = partgroup.GroupSnapTombstone
	kvStreamEntryIterator = partgroup.KVStreamEntryIterator
)
