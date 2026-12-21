.PHONY: help
help: ## Print help
	@grep -E '^[/a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

.PHONY: dev
dev: ## Build dev binary with goreleaser
	goreleaser build --single-target --snapshot --clean

.PHONY: run
run: ## Run dev server in test mode
	TEST_MODE=true LOG_LEVEL=info DEBUG=1 go run ./cmd dev --tick=50 --no-poll --verbose $(PARAMS)

.PHONY: debug
debug: ## Run dev server with Delve debugger
	TEST_MODE=true LOG_LEVEL=trace DEBUG=1 dlv debug ./cmd --headless --listen=127.0.0.1:40000 --continue --accept-multiclient --log -- dev --tick=50 --no-poll --no-discovery --verbose $(PARAMS)

.PHONY: xgo
xgo: ## Cross-compile for multiple platforms
	xgo -pkg cmd -ldflags="-s -w" -out build/inngest -targets "linux/arm64,linux/amd64,darwin/arm64,darwin/amd64" .

.PHONY: test
test: ## Run tests and linter
	go test -timeout 30m -race -count=1 $(shell go list ./... | grep -v tests)
	golangci-lint run

.PHONY: vendor
vendor: ## Update vendored dependencies
	go install github.com/goware/modvendor@latest
	go mod tidy && go mod vendor && modvendor -copy="**/*.a" -v

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run --verbose

.PHONY: e2e
e2e: ## Run end-to-end tests
	./tests.sh

.PHONY: e2e-golang
e2e-golang: ## Run Go SDK e2e tests
	SDK_URL=http://localhost:3000/api/inngest API_URL=http://localhost:8288 go test ./tests/golang -v -count=1

.PHONY: gen
gen: ## Run all code generators
	go generate ./...
	make gql schema-dump queries constraintapi-snapshots tygo

.PHONY: protobuf
protobuf: ## Generate protobuf files
	# HttpBody uses the upstream Go package and cannot share the source-relative annotations output directory.
	buf generate --exclude-path proto/third_party/google/api/httpbody.proto
	buf generate --path proto/api/v2 --template proto/api/v2/buf.gen.yaml
	buf generate --path proto/connect/v1 --template proto/connect/v1/buf.gen.yaml
	buf generate --path proto/debug/v1 --template proto/debug/v1/buf.gen.yaml
	buf generate --path proto/state/v2 --template proto/state/v2/buf.gen.yaml
	buf generate --path proto/constraintapi/v1 --template proto/constraintapi/v1/buf.gen.yaml
	buf generate --path proto/queue/v1 --template proto/queue/v1/buf.gen.yaml
	go generate ./...
	go mod tidy

# $GOBIN must be set and be in your path for this to work
.PHONY: queries
queries: ## Generate sqlc queries
	nix develop --command sqlc generate

.PHONY: schema-dump
schema-dump: ## Dump SQLite and Postgres schema files from migrations
	go run ./tools/schema-dump

.PHONY: snapshot
snapshot: ## Build release snapshot
	goreleaser release --snapshot --skip=publish --clean

.PHONY: build-ui
build-ui: ## Build dev server UI
	cd ui/apps/dev-server-ui && pnpm install --frozen-lockfile
	cd ui/apps/dev-server-ui && pnpm build
	cp -r ./ui/apps/dev-server-ui/dist/* ./pkg/devserver/static/

.PHONY: openapi
openapi: ## Generate intermediate OpenAPI specifications
	@echo "Validating examples JSON structure..."
	@cd tools/convert-openapi && go test -run TestExamplesJSONStructure -v
	@echo "Generating protobuf files..."
	@# Generate OpenAPI v2 directly using protoc due to buf configuration issues
	@mkdir -p docs/openapi/v2
	cd proto && protoc --proto_path=. --proto_path=third_party \
		--openapiv2_out=../docs/openapi/v2 \
		--openapiv2_opt=allow_delete_body=true \
		--openapiv2_opt=enable_field_deprecation=true \
		--openapiv2_opt=json_names_for_fields=true \
		api/v2/service.proto
	@echo "Converting OpenAPI v2 to v3..."
	go run ./tools/convert-openapi docs/openapi/v2 docs/openapi/v3

.PHONY: docs
docs: openapi ## Generate public OpenAPI specifications and API docs pages
	pnpm --dir docs/api-docs install --frozen-lockfile
	pnpm --dir docs/api-docs generate

.PHONY: build
build: ## Build release binaries
	goreleaser build

.PHONY: gql
gql: ## Generate GraphQL code
	go run github.com/99designs/gqlgen --verbose --config ./pkg/coreapi/gqlgen.yml

.PHONY: tygo
tygo: ## Generate TypeScript types from Go structs
	go run github.com/gzuidhof/tygo@latest generate
	cd ui && pnpx prettier@2.8.8 --write --no-config --single-quote --print-width 100 "packages/components/src/generated/**/*.ts"

.PHONY: constraintapi-snapshots
constraintapi-snapshots: ## Regenerate constraint API Lua snapshots
	@echo "Regenerating constraint API Lua script snapshots..."
	rm -rf pkg/constraintapi/testdata/snapshots
	cd pkg/constraintapi && go test -run TestLuaScriptSnapshots .

.PHONY: clean
clean: ## Remove build artifacts
	rm -f __debug_bin*
	rm -rf docs/openapi/v2/*
	rm -rf docs/openapi/v3/api/v2/*

EVERYSTATE ?= everystate
TLA_WORKERS ?= auto
ifndef SHARD_TLA_WORKERS
SHARD_TLA_WORKERS := $(shell n=$$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 1); w=$$((n - 4)); if [ $$w -lt 1 ]; then echo 1; else echo $$w; fi)
endif
STATESTORE_SPEC_DIR := pkg/experimental/statestore/cluster/spec
STATESTORE_QUEUE_SPEC_DIR := pkg/experimental/statestore/queue/spec
STATESTORE_SHARD_SPEC_DIR := pkg/experimental/statestore/shard/spec
STATESTORE_CHAOS_SEEDS ?= 5
STATESTORE_TLA_SIM_NUM ?= 2000

.PHONY: statestore-tla
statestore-tla: ## Model-check all positive statestore TLA+ specs with everystate
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; cd $(STATESTORE_SPEC_DIR); \
	for pair in \
		"StateStoreProtocol_Commit.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_ExpandShrink.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_Failover.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_Transfer.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_Liveness.cfg:StateStoreProtocol.tla:-deadlock" \
		"StateStoreProtocol_DiskLoss.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_DiskLossElect.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_DiskLossExpand.cfg:StateStoreProtocol.tla" \
		"StateStoreProtocol_DiskLossLiveness.cfg:StateStoreProtocol.tla" \
		"ReplicaActor.cfg:ReplicaActor.tla" \
		"ReplicaDeathTimer.cfg:ReplicaDeathTimer.tla" \
		"ReplicatorPeer.cfg:ReplicatorPeer.tla" \
		"ReplicatorPeer_IdleLiveness.cfg:ReplicatorPeer.tla" \
		"ReplicatorPeer_ExpandContinuousWrites.cfg:ReplicatorPeer.tla" \
		"RunPipeline.cfg:RunPipeline.tla" \
		"KVPipeline.cfg:KVPipeline.tla" \
		"IdemPipeline.cfg:IdemPipeline.tla" \
		"CatchupSession.cfg:CatchupSession.tla" \
		"CatchupSession_Stream.cfg:CatchupSession.tla:-lncheck final" \
		"CatchupDelta.cfg:CatchupDelta.tla:-lncheck final" \
		"CatchupSession_ReplayFasterThanWrites.cfg:CatchupSession.tla:-lncheck final" \
		"CatchupSession_PrewarmOnOverflow.cfg:CatchupSession.tla:-lncheck final" \
		"CatchupSession_Install.cfg:CatchupSession.tla:-lncheck final" \
		"QueueCatchupReplay.cfg:QueueCatchupReplay.tla:-lncheck final" \
		"StuckFenceEscalation.cfg:StuckFenceEscalation.tla" \
		"SharedWALReclaim_CandidateEscalate.cfg:SharedWALReclaim.tla" \
		"SharedWALReclaim_FencedReplayForever.cfg:SharedWALReclaim.tla" \
		"RaftMembership_DiscoveryExpect2.cfg:RaftMembership.tla" \
		"RaftMembership_JoinWithFreshID.cfg:RaftMembership.tla" \
		"RaftMembership_JoinWithExistingID.cfg:RaftMembership.tla" \
		"RaftMembership_AddressReuse.cfg:RaftMembership.tla" \
		"RaftMembership_DiscoveryLiveness.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_DesignNoVoteGuard.cfg:RaftMembership.tla" \
		"RaftMembership_StaticPeersEmptyRestart.cfg:RaftMembership.tla" \
		"RaftMembership_InMemoryRestart.cfg:RaftMembership.tla" \
		"RaftMembership_PromoteCrash.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_PrunedNonvoterRestart.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_PartitionedMember.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_JoinOnlyTarget.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_RemovedRestart.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_OperatorRemove.cfg:RaftMembership.tla"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec)"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) -deadlock $$flags -config "$$cfg" "$$spec"; \
	done
	@# ClusterPartitionMove, OutboxOutcome, and IdemColocation specs run with deadlock checking ON so any wedged state fails CI.
	@set -e; cd $(STATESTORE_SPEC_DIR); \
	for pair in \
		"ClusterPartitionMove.cfg:ClusterPartitionMove.tla" \
		"ClusterPartitionMove_Liveness.cfg:ClusterPartitionMove.tla:-lncheck final" \
		"OutboxOutcome.cfg:OutboxOutcome.tla" \
		"OutboxOutcome_Ops3.cfg:OutboxOutcome.tla" \
		"OutboxOutcome_MultiSource.cfg:OutboxOutcome.tla" \
		"OutboxOutcome_ConcurrentMoves.cfg:OutboxOutcome.tla:-lncheck final" \
		"OutboxOutcome_Liveness.cfg:OutboxOutcome.tla:-lncheck final" \
		"IdemColocation.cfg:IdemColocation.tla" \
		"IdemColocation_Liveness.cfg:IdemColocation.tla:-lncheck final"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec) [deadlock check ON]"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) $$flags -config "$$cfg" "$$spec"; \
	done
	@# these two cfgs turn every area on and do not finish exhaustively.
	@set -e; cd $(STATESTORE_SPEC_DIR); \
	for cfg in StateStoreProtocol_DurableAcks.cfg StateStoreProtocol_Expand.cfg; do \
		echo "==> Simulating $$cfg (StateStoreProtocol.tla)"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) -deadlock -simulate num=$(STATESTORE_TLA_SIM_NUM) -depth 60 -config "$$cfg" StateStoreProtocol.tla; \
	done
	@set -e; cd $(STATESTORE_QUEUE_SPEC_DIR); \
	for pair in \
		"QueuePipeline.cfg:QueuePipeline.tla" \
		"QueuePipeline_Follower.cfg:QueuePipeline.tla" \
		"QueuePipeline_CkptOffColdGate.cfg:QueuePipeline.tla" \
		"QueuePipeline_CommitIgnoresReset.cfg:QueuePipeline.tla" \
		"QueueSemantics.cfg:QueueSemantics.tla" \
		"QueueSemantics_ScavengeDrop.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileRepairLiveness.cfg:QueueSemantics.tla:-lncheck final" \
		"CommitLeaseAtomicity.cfg:CommitLeaseAtomicity.tla" \
		"QueueStageOrder.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_Liveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_Relaxed.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedLiveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_ApplyRetry.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedCountLSNNoPendingCheck.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedCountLSNTwoWorkers.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedCountLSNLiveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_RelaxedLiveCheck.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedLiveCheckNoPendingCheck.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedLiveCheckTwoWorkers.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedLiveCheckLiveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_ExactLiveCheck.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_FloorAtAssign.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_FloorAtAssignLiveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_FloorAtAssignThreeStagers.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_ExactLiveCheckFloorAtAssign.cfg:QueueStageOrder.tla" \
		"QueueWorkConservation.cfg:QueueWorkConservation.tla" \
		"QueueColdCopies.cfg:QueueColdCopies.tla" \
		"QueueColdCopies_Repair.cfg:QueueColdCopies.tla" \
		"QueueColdCopies_Crash.cfg:QueueColdCopies.tla" \
		"QueueColdCopies_WheelCheckpoint.cfg:QueueColdCopies.tla" \
		"QueueColdCopies_CkptOffColdGate.cfg:QueueColdCopies.tla" \
		"QueueColdCopies_CkptOffColdGateWheel.cfg:QueueColdCopies.tla" \
		"QueueColdTombstoneGC.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_Respill.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_Reschedule.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_TwoItems.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_CkptOffColdGate.cfg:QueueColdTombstoneGC.tla" \
		"QueueApplyLifecycle.cfg:QueueApplyLifecycle.tla" \
		"QueueApplyLifecycle_CkptOffColdGate.cfg:QueueApplyLifecycle.tla" \
		"QueueColdTombstoneGC_RestoreDuringCkpt.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_RestoreUngatedCommit.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_DropClearance.cfg:QueueColdTombstoneGC.tla" \
		"QueueColdTombstoneGC_DropClearanceCkptOffColdGate.cfg:QueueColdTombstoneGC.tla"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec)"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) -deadlock $$flags -config "$$cfg" "$$spec"; \
	done
	@# QueueDirectToCold and ColdlogRelocationGC run with deadlock checking ON so any wedged state fails CI.
	@set -e; cd $(STATESTORE_QUEUE_SPEC_DIR); \
	for pair in \
		"QueueDirectToCold.cfg:QueueDirectToCold.tla" \
		"QueueDirectToCold_Liveness.cfg:QueueDirectToCold.tla:-lncheck final" \
		"ColdlogRelocationGC.cfg:ColdlogRelocationGC.tla" \
		"ColdlogRelocationGC_Liveness.cfg:ColdlogRelocationGC.tla:-lncheck final"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec) [deadlock check ON]"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) $$flags -config "$$cfg" "$$spec"; \
	done

.PHONY: statestore-tla-slow
statestore-tla-slow: ## Model-check the statestore TLA+ specs that take more than a minute
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; cd $(STATESTORE_SPEC_DIR); \
	for pair in \
		"SharedWALReclaim_IfFollowerFenceEnds.cfg:SharedWALReclaim.tla" \
		"SharedWALReclaim_FencedFollowerEscalation.cfg:SharedWALReclaim.tla" \
		"SharedWALReclaim_ShrinkStuckInSyncFollower.cfg:SharedWALReclaim.tla" \
		"SharedWALReclaim_FormerPrimaryEscalation.cfg:SharedWALReclaim.tla" \
		"CatchupSession_WritePacing.cfg:CatchupSession.tla:-deadlock -lncheck final" \
		"CatchupSession_PaceOnReplayBudgetExpiry.cfg:CatchupSession.tla:-deadlock -lncheck final" \
		"CatchupSession_WritesKeepUpWithReplay.cfg:CatchupSession.tla:-deadlock -lncheck final" \
		"StateStoreProtocol_DiskLossNoPromoteCheck.cfg:StateStoreProtocol.tla" \
		"RaftMembership.cfg:RaftMembership.tla" \
		"RaftMembership_Liveness.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_Discovery.cfg:RaftMembership.tla" \
		"RaftMembership_AddressReuseLiveness.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_FiveVoters.cfg:RaftMembership.tla:-lncheck final" \
		"RaftMembership_LaggingVoter.cfg:RaftMembership.tla:-lncheck final"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec)"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) $$flags -config "$$cfg" "$$spec"; \
	done

# each cfg below models a known limitation of the code.  the target fails when
# a cfg passes, so a fix must move its cfg out of this list on purpose.
.PHONY: statestore-tla-queue-slow
statestore-tla-queue-slow: ## Model-check the queue TLA+ specs that take more than two minutes
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; cd $(STATESTORE_QUEUE_SPEC_DIR); \
	for pair in \
		"QueuePipeline_Follower_CkptOffColdGate.cfg:QueuePipeline.tla" \
		"QueueSemantics_Finalize.cfg:QueueSemantics.tla" \
		"QueueSemantics_FinalizeCancels.cfg:QueueSemantics.tla" \
		"QueueSemantics_FinalizeCommitLease.cfg:QueueSemantics.tla" \
		"QueueSemantics_FinalizeLiveness.cfg:QueueSemantics.tla:-lncheck final" \
		"QueueSemantics_FinalizeSingleton.cfg:QueueSemantics.tla" \
		"QueueSemantics_FinalizeReconcileRepairs.cfg:QueueSemantics.tla:-lncheck final" \
		"QueueSemantics_ReconcileLiveCheck.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileLiveCheckLostCount.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileLiveCheckSharedKey.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileAddMissingLocked.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileCountLSN.cfg:QueueSemantics.tla" \
		"QueueSemantics_ReconcileRepairLivenessSharedKey.cfg:QueueSemantics.tla:-lncheck final" \
		"QueueSemantics_ReconcileFinalizeLiveness.cfg:QueueSemantics.tla:-lncheck final" \
		"QueueStageOrder_Claims.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_PendingLiveness.cfg:QueueStageOrder.tla:-lncheck final" \
		"QueueStageOrder_RelaxedCountLSNAllOps.cfg:QueueStageOrder.tla" \
		"QueueStageOrder_RelaxedLiveCheckAllOps.cfg:QueueStageOrder.tla"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		echo "==> Checking $$cfg ($$spec)"; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) -deadlock $$flags -config "$$cfg" "$$spec"; \
	done

.PHONY: statestore-tla-known
statestore-tla-known: ## Verify each statestore TLA+ known-limitation cfg still fails
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; cd $(STATESTORE_SPEC_DIR); \
	failed=0; \
	for pair in \
		"CatchupSession_LiveStreamRate.cfg:CatchupSession.tla" \
		"CatchupSession_SlowReplay.cfg:CatchupSession.tla" \
		"SharedWALReclaim_OpenFencedForever.cfg:SharedWALReclaim.tla" \
		"SharedWALReclaim_InSyncFenceForever.cfg:SharedWALReclaim.tla" \
		"RaftMembership_OpenRemovedRejoin.cfg:RaftMembership.tla" \
		"RaftMembership_OpenJoinRemoveRace.cfg:RaftMembership.tla"; do \
		cfg="$${pair%%:*}"; rest="$${pair#*:}"; spec="$${rest%%:*}"; \
		flags=""; [ "$$rest" = "$$spec" ] || flags="$${rest#*:}"; \
		set +e; \
		$(EVERYSTATE) -workers $(TLA_WORKERS) $$flags -config "$$cfg" "$$spec" >/dev/null 2>&1; \
		code=$$?; \
		set -e; \
		if [ "$$code" -eq 12 ] || [ "$$code" -eq 13 ]; then \
			echo "OK (known limitation still fails, code=$$code): $$cfg"; \
		else \
			echo "FAIL (known limitation no longer fails, got $$code): $$cfg"; \
			failed=1; \
		fi; \
	done; \
	exit $$failed

# statestore-tla-shard runs the shard specs with the deadlock check on.  each
# spec has a Done step that is enabled only in its Finished state, so a stuck
# state inside the model bounds fails the run.
.PHONY: statestore-tla-shard
statestore-tla-shard: ## Model-check the shared shard runtime TLA+ specs (ShardCommit/Apply/Install + overlay, commit liveness, and quiesce liveness)
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; cd $(STATESTORE_SHARD_SPEC_DIR); \
	for pair in \
		"ShardCommit.cfg:ShardCommit.tla" \
		"ShardCommit_Overlay.cfg:ShardCommit.tla" \
		"ShardCommit_BufferedPrimary.cfg:ShardCommit.tla" \
		"ShardCommit_Liveness.cfg:ShardCommit.tla" \
		"ShardApply.cfg:ShardApply.tla" \
		"ShardApply_Liveness.cfg:ShardApply.tla" \
		"ShardApply_PrimaryPreCommit.cfg:ShardApply.tla" \
		"ShardApplyPause.cfg:ShardApplyPause.tla" \
		"ShardInstall.cfg:ShardInstall.tla"; do \
		cfg="$${pair%%:*}"; spec="$${pair##*:}"; \
		echo "==> Checking $$cfg ($$spec) [workers=$(SHARD_TLA_WORKERS)]"; \
		$(EVERYSTATE) -workers $(SHARD_TLA_WORKERS) -config "$$cfg" "$$spec"; \
	done

.PHONY: statestore-tla-bugs
statestore-tla-bugs: ## Verify all statestore TLA+ *_Bug*.cfg models fail with the violation on their EXPECT line
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	@set -e; failed=0; \
	cd $(CURDIR)/$(STATESTORE_SPEC_DIR); \
	for cfg in *_Bug*.cfg; do \
		spec="$${cfg%%_Bug*}.tla"; \
		flags=""; case "$$cfg" in RaftMembership_*) flags="-lncheck final";; esac; \
		$(CURDIR)/scripts/check-tla-bug.sh $(EVERYSTATE) $(TLA_WORKERS) "$$cfg" "$$spec" -deadlock $$flags || failed=1; \
	done; \
	cd $(CURDIR)/$(STATESTORE_QUEUE_SPEC_DIR); \
	for cfg in *_Bug*.cfg; do \
		spec="$${cfg%%_Bug*}.tla"; \
		$(CURDIR)/scripts/check-tla-bug.sh $(EVERYSTATE) $(TLA_WORKERS) "$$cfg" "$$spec" -deadlock || failed=1; \
	done; \
	cd $(CURDIR)/$(STATESTORE_SHARD_SPEC_DIR); \
	for cfg in Shard*_Bug*.cfg; do \
		spec="$${cfg%%_Bug*}.tla"; \
		$(CURDIR)/scripts/check-tla-bug.sh $(EVERYSTATE) $(SHARD_TLA_WORKERS) "$$cfg" "$$spec" || failed=1; \
	done; \
	exit $$failed

.PHONY: statestore-tla-coverage
statestore-tla-coverage: ## Verify shard spec assume-guarantee links and TLA+ model action coverage
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 ./pkg/experimental/statestore/cluster -run 'TestSpecAssumptionsAreProved|TestShardModelActionCoverage'

.PHONY: statestore-tla-conform
statestore-tla-conform: ## Run Go trace conformance tests against cluster, shard & queue TLA+ specs
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestEverystateTraceConformance|TestReplicaRebalanceDeathTimerConformance|TestActorConform|TestKVPipelineEverystateConform|TestKVPipelineClusterEverystateConform|TestShardEverystateConform|TestShardSpecSharing|TestStuckFenceEscalationConform|TestQueueCatchupReplayConform|TestCatchupDeltaConform' ./pkg/experimental/statestore/cluster
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestShardRuntimeTraceConform' ./pkg/experimental/statestore/shard
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestOutboxConform' ./pkg/experimental/statestore/outbox
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestIdemConform' ./pkg/experimental/statestore/idem
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestQueuePipelineConform|TestQueueSemanticsConform|TestQueueFinalizeConform|TestCommitLeaseAtomicityConform|TestQueueWorkConservationConform|TestQueueColdCopiesConform|TestQueueColdCopiesDrainStepsConform|TestQueueColdTombstoneGCConform' ./pkg/experimental/statestore/queue/engine
	REQUIRE_EVERYSTATE=1 CGO_ENABLED=0 go test -v -count=1 -run 'TestQueueV2ColdlogConform|TestQueueV2DirectColdConform' ./pkg/experimental/statestore/queue/v2

.PHONY: statestore-tla-conform-chaos
statestore-tla-conform-chaos: ## Run chaos trace conformance (STATESTORE_CHAOS_SEEDS=5) against TLA+ specs
	@command -v $(EVERYSTATE) >/dev/null 2>&1 || { echo "error: $(EVERYSTATE) not found in PATH"; exit 1; }
	CGO_ENABLED=0 go test -v -count=1 -run TestGateAcknowledgedWriteDurabilityChaos ./pkg/experimental/statestore/cluster -statestore.chaos.conform -statestore.chaos.seeds=$(STATESTORE_CHAOS_SEEDS)
	CGO_ENABLED=0 go test -v -count=1 -run TestActorConformChaos ./pkg/experimental/statestore/cluster -statestore.actor.conform.chaos=$(STATESTORE_CHAOS_SEEDS)
	CGO_ENABLED=0 go test -v -count=1 -run TestKVPipelineClusterConformChaos ./pkg/experimental/statestore/cluster -statestore.kv.conform.chaos=$(STATESTORE_CHAOS_SEEDS)

# statestore-tla-all runs every target with SHARD_TLA_WORKERS (ncpu - 4) in
# place of TLA_WORKERS, so four cores stay free for the rest of the machine.
.PHONY: statestore-tla-all
statestore-tla-all: ## Run all statestore TLA+ model checks, shard specs, bug checks, action coverage, and trace conformance
	$(MAKE) TLA_WORKERS=$(SHARD_TLA_WORKERS) SHARD_TLA_WORKERS=$(SHARD_TLA_WORKERS) statestore-tla statestore-tla-queue-slow statestore-tla-shard statestore-tla-bugs statestore-tla-coverage statestore-tla-conform

.PHONY: statestore-queue-oracles-long
statestore-queue-oracles-long: ## Run the three randomized queue oracles for seeds 1 to 40 at 1000 steps each, with the coldqueue placement points on
	QUEUE_ORACLE_LONG=1 QUEUE_PLACEMENT_BUGGIFY=1 CGO_ENABLED=0 go test -count=1 -timeout 60m -run 'TestConformanceDifferentialOracleAndQuiescence|TestConformanceRealColdOracleExactOrderAndCounters|TestEndToEndSimFSFaultAndQuiescence|TestColdCopyPlacement_' ./pkg/experimental/statestore/queue/engine

.PHONY: statestore-lockrank
statestore-lockrank: ## Run the statestore KV, queue, idem & run tests with the lock-order checker of pkg/experimental/statestore/internal/lockrank
	go test -count=1 -race -tags lockrank ./pkg/experimental/statestore/internal/lockrank/ ./pkg/experimental/statestore/shard/... ./pkg/experimental/statestore/kvstore/engine/
	go test -count=1 -race -tags lockrank -run 'TestKVShard|TestKVPrereq|TestKVPipelineEverystateConform|TestKVPipelineClusterEverystateConform|TestQueueShard|TestQueuePrereq|TestIdem|TestRun' ./pkg/experimental/statestore/cluster/
	go test -count=1 -race -tags lockrank ./pkg/experimental/statestore/queue/engine/ ./pkg/experimental/statestore/queue/engine/cold/ ./pkg/experimental/statestore/record/engine/ ./pkg/experimental/statestore/record/engine/cold/ ./pkg/experimental/statestore/coldlog/ ./pkg/experimental/statestore/queue/coldstore/ ./pkg/experimental/statestore/queue/v2/
