package cluster

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestShardSpecSharing verifies cross-directory TLA+ module sharing:
//   - cluster/spec/ and queue/spec/ contain relative symlinks to ../../shard/spec/
//     for ShardLSN.tla, ShardCommit.tla, ShardApply.tla, and ShardInstall.tla
//     (no generated copies).
//   - everystate can load ShardLSN via both EXTENDS and INSTANCE through both
//     symlinks in both model-checking and trace-conformance modes.
func TestShardSpecSharing(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	statestoreRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), ".."))

	sharedSpecs := []string{
		"ShardLSN.tla",
		"ShardCommit.tla",
		"ShardApply.tla",
		"ShardInstall.tla",
	}

	specDirs := []struct {
		name string
		dir  string
	}{
		{"cluster_spec", filepath.Join(statestoreRoot, "cluster", "spec")},
		{"queue_spec", filepath.Join(statestoreRoot, "queue", "spec")},
	}

	for _, specFile := range sharedSpecs {
		canonicalTarget, err := filepath.EvalSymlinks(filepath.Join(statestoreRoot, "shard", "spec", specFile))
		require.NoError(t, err, "missing canonical shard spec %s", specFile)
		wantRelTarget := "../../shard/spec/" + specFile

		for _, sd := range specDirs {
			linkPath := filepath.Join(sd.dir, specFile)
			info, err := os.Lstat(linkPath)
			require.NoError(t, err, "missing symlink %s", linkPath)
			require.NotZero(t, info.Mode()&os.ModeSymlink, "%s must be a symlink, not a generated copy", linkPath)

			rawTarget, err := os.Readlink(linkPath)
			require.NoError(t, err)
			require.Equal(t, wantRelTarget, rawTarget, "%s symlink target must stay relative", linkPath)

			resolved, err := filepath.EvalSymlinks(linkPath)
			require.NoError(t, err)
			require.Equal(t, canonicalTarget, resolved, "%s must resolve to shard/spec/%s", linkPath, specFile)
		}
	}

	everystateBin := lookupEverystateBinary(t)
	workers := fmt.Sprint(max(1, runtime.NumCPU()-4))

	const probeExtendsTLA = `------------------------------ MODULE ProbeExtends ------------------------------
EXTENDS ShardLSN

VARIABLES K, P, C, D, S, A, R, F, Q, lastID

Init ==
    /\ K = 0 /\ P = 0 /\ C = 0 /\ D = 0 /\ S = 0
    /\ A = 0 /\ R = 0 /\ F = 0 /\ Q = 0
    /\ lastID = StagedRecordID(0, 0, 0)

Stage ==
    /\ S < 2
    /\ S' = S + 1
    /\ lastID' = StagedRecordID(1, S + 1, 1)
    /\ UNCHANGED <<K, P, C, D, A, R, F, Q>>

MakeDurable ==
    /\ D < S
    /\ D' = S
    /\ UNCHANGED <<K, P, C, S, A, R, F, Q, lastID>>

Commit ==
    /\ Q < D
    /\ Q' = D
    /\ C' = D
    /\ UNCHANGED <<K, P, D, S, A, R, F, lastID>>

Apply ==
    /\ A < C
    /\ A' = C
    /\ UNCHANGED <<K, P, C, D, S, R, F, Q, lastID>>

Done ==
    /\ S = 2 /\ D = 2 /\ C = 2 /\ A = 2
    /\ UNCHANGED <<K, P, C, D, S, A, R, F, Q, lastID>>

Next == Stage \/ MakeDurable \/ Commit \/ Apply \/ Done

Inv ==
    /\ LSNOrder(K, P, C, D, S, A, R, F)
    /\ PrimaryQuorumOrder(C, Q, D)
    /\ InitialRecoveryCommit(C, P, K, R, D) <= D
=============================================================================
`

	const probeInstanceTLA = `------------------------------ MODULE ProbeInstance ------------------------------
EXTENDS Naturals

L == INSTANCE ShardLSN

VARIABLES K, P, C, D, S, A, R, F, Q, lastID

Init ==
    /\ K = 0 /\ P = 0 /\ C = 0 /\ D = 0 /\ S = 0
    /\ A = 0 /\ R = 0 /\ F = 0 /\ Q = 0
    /\ lastID = L!StagedRecordID(0, 0, 0)

Stage ==
    /\ S < 2
    /\ S' = S + 1
    /\ lastID' = L!StagedRecordID(1, S + 1, 1)
    /\ UNCHANGED <<K, P, C, D, A, R, F, Q>>

MakeDurable ==
    /\ D < S
    /\ D' = S
    /\ UNCHANGED <<K, P, C, S, A, R, F, Q, lastID>>

Commit ==
    /\ Q < D
    /\ Q' = D
    /\ C' = D
    /\ UNCHANGED <<K, P, D, S, A, R, F, lastID>>

Apply ==
    /\ A < C
    /\ A' = C
    /\ UNCHANGED <<K, P, C, D, S, R, F, Q, lastID>>

Done ==
    /\ S = 2 /\ D = 2 /\ C = 2 /\ A = 2
    /\ UNCHANGED <<K, P, C, D, S, A, R, F, Q, lastID>>

Next == Stage \/ MakeDurable \/ Commit \/ Apply \/ Done

Inv ==
    /\ L!LSNOrder(K, P, C, D, S, A, R, F)
    /\ L!PrimaryQuorumOrder(C, Q, D)
    /\ L!InitialRecoveryCommit(C, P, K, R, D) <= D
=============================================================================
`

	const probeCfg = `INIT Init
NEXT Next
INVARIANT Inv
`

	const validTrace = `{"state":{"K":0,"P":0,"C":0,"D":0,"S":0,"A":0,"R":0,"F":0,"Q":0,"lastID":{"term":0,"lsn":0,"stageGen":0}}}
{"action":"Stage","state":{"K":0,"P":0,"C":0,"D":0,"S":1,"A":0,"R":0,"F":0,"Q":0,"lastID":{"term":1,"lsn":1,"stageGen":1}}}
{"action":"MakeDurable","state":{"K":0,"P":0,"C":0,"D":1,"S":1,"A":0,"R":0,"F":0,"Q":0,"lastID":{"term":1,"lsn":1,"stageGen":1}}}
{"action":"Commit","state":{"K":0,"P":0,"C":1,"D":1,"S":1,"A":0,"R":0,"F":0,"Q":1,"lastID":{"term":1,"lsn":1,"stageGen":1}}}
{"action":"Apply","state":{"K":0,"P":0,"C":1,"D":1,"S":1,"A":1,"R":0,"F":0,"Q":1,"lastID":{"term":1,"lsn":1,"stageGen":1}}}
`

	const invalidTrace = `{"state":{"K":0,"P":0,"C":0,"D":0,"S":0,"A":0,"R":0,"F":0,"Q":0,"lastID":{"term":0,"lsn":0,"stageGen":0}}}
{"action":"Commit","state":{"K":0,"P":0,"C":1,"D":0,"S":0,"A":0,"R":0,"F":0,"Q":1,"lastID":{"term":0,"lsn":0,"stageGen":0}}}
`

	probes := []struct {
		name string
		file string
		src  string
	}{
		{"EXTENDS", "ProbeExtends.tla", probeExtendsTLA},
		{"INSTANCE", "ProbeInstance.tla", probeInstanceTLA},
	}

	for _, sd := range specDirs {
		t.Run(sd.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			// Chain through the repository symlink in cluster/spec or queue/spec
			// without writing untracked probe files into the source tree.
			repoLink := filepath.Join(sd.dir, "ShardLSN.tla")
			require.NoError(t, os.Symlink(repoLink, filepath.Join(tmpDir, "ShardLSN.tla")))

			cfgPath := filepath.Join(tmpDir, "Probe.cfg")
			require.NoError(t, os.WriteFile(cfgPath, []byte(probeCfg), 0o600))
			validTracePath := filepath.Join(tmpDir, "valid.jsonl")
			require.NoError(t, os.WriteFile(validTracePath, []byte(validTrace), 0o600))
			invalidTracePath := filepath.Join(tmpDir, "invalid.jsonl")
			require.NoError(t, os.WriteFile(invalidTracePath, []byte(invalidTrace), 0o600))

			for _, p := range probes {
				t.Run(p.name, func(t *testing.T) {
					specPath := filepath.Join(tmpDir, p.file)
					require.NoError(t, os.WriteFile(specPath, []byte(p.src), 0o600))

					// 1. Model checking via everystate (never -workers auto).
					mcCmd := exec.Command(everystateBin, "-workers", workers, "-config", cfgPath, specPath)
					mcOut, err := mcCmd.CombinedOutput()
					require.NoError(t, err, "everystate model check failed for %s/%s:\n%s", sd.name, p.name, string(mcOut))

					// 2. Trace conformance on valid trace.
					confCmd := exec.Command(everystateBin, "conform", "-config", cfgPath, "-trace", validTracePath, specPath)
					confOut, err := confCmd.CombinedOutput()
					require.NoError(t, err, "everystate conform failed on valid trace for %s/%s:\n%s", sd.name, p.name, string(confOut))

					// 3. Negative control: invalid trace must be rejected.
					badCmd := exec.Command(everystateBin, "conform", "-config", cfgPath, "-trace", invalidTracePath, specPath)
					badOut, err := badCmd.CombinedOutput()
					require.Error(t, err, "everystate conform unexpectedly accepted invalid trace for %s/%s:\n%s", sd.name, p.name, string(badOut))
				})
			}
		})
	}
}
