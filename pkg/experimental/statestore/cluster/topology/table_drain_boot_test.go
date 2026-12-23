package topology

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTableDrainBootScopedVsOperator(t *testing.T) {
	tbl := NewTable()
	var err error
	tbl, err = tbl.Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
			{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	drainTrue := true
	drainFalse := false

	// 1. Boot-scoped shutdown drain sets Drain=true and DrainBootID="boot-1".
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1",
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Equal(t, "boot-1", tbl.Nodes["n1"].DrainBootID)

	// Re-registering with the SAME BootID keeps the boot-scoped drain active.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Equal(t, "boot-1", tbl.Nodes["n1"].DrainBootID)

	// Rebooting with a NEW BootID automatically clears boot-scoped shutdown drain.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1b", Voter: true},
	})
	require.NoError(t, err)
	require.False(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// 2. Operator-initiated drain (DrainBootID == "") survives node restarts.
	tbl, err = tbl.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n2",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n2"].Drain)
	require.Empty(t, tbl.Nodes["n2"].DrainBootID)

	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2b", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n2"].Drain)
	require.Empty(t, tbl.Nodes["n2"].DrainBootID)

	// 3. Clearing drain (Drain=false) clears DrainBootID as well.
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1b",
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Equal(t, "boot-1b", tbl.Nodes["n1"].DrainBootID)

	tbl, err = tbl.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n1",
		Drain:  &drainFalse,
	})
	require.NoError(t, err)
	require.False(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// 4. JSON round-trip preserves DrainBootID.
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1b",
	})
	require.NoError(t, err)
	enc, err := json.Marshal(tbl)
	require.NoError(t, err)
	dec, err := DecodeTable(enc)
	require.NoError(t, err)
	require.True(t, dec.Nodes["n1"].Drain)
	require.Equal(t, "boot-1b", dec.Nodes["n1"].DrainBootID)

	// Command JSON round-trip preserves DrainBootID.
	cmdBytes, err := EncodeCommand(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1b",
	})
	require.NoError(t, err)
	decCmd, err := DecodeCommand(cmdBytes)
	require.NoError(t, err)
	require.Equal(t, "boot-1b", decCmd.DrainBootID)
}

func TestTableDrainRejectsStaleBootID(t *testing.T) {
	tbl := NewTable()
	var err error
	tbl, err = tbl.Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
			{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	// n1 crashes and quickly restarts as boot-2 before boot-1's shutdown drain commits.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-2", Voter: true},
	})
	require.NoError(t, err)
	require.Equal(t, "boot-2", tbl.Nodes["n1"].BootID)
	require.False(t, tbl.Nodes["n1"].Drain)

	drainTrue := true
	degradedTrue := true

	// Late boot-1 shutdown drain is rejected and leaves boot-2 untouched.
	_, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Degraded:    &degradedTrue,
		Drain:       &drainTrue,
		DrainBootID: "boot-1",
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.False(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)
	require.False(t, tbl.Nodes["n1"].Degraded)

	// Any other mismatched boot ID is also rejected.
	_, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-unknown",
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.False(t, tbl.Nodes["n1"].Drain)

	// Drain matching the current boot ID succeeds.
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-2",
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Equal(t, "boot-2", tbl.Nodes["n1"].DrainBootID)
}

func TestTableDrainOperatorPermanentVsBootScopedRace(t *testing.T) {
	tbl := NewTable()
	var err error
	tbl, err = tbl.Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
			{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	drainTrue := true
	drainFalse := false

	// 1. Operator sets permanent maintenance drain on n1.
	tbl, err = tbl.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n1",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// Racing boot-scoped shutdown drain from current boot-1 must NOT downgrade
	// the operator's permanent drain to boot-scoped.
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1",
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// When n1 restarts as boot-1b, the operator's permanent drain survives.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1b", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// Operator clearing drain clears Drain and DrainBootID.
	tbl, err = tbl.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n1",
		Drain:  &drainFalse,
	})
	require.NoError(t, err)
	require.False(t, tbl.Nodes["n1"].Drain)
	require.Empty(t, tbl.Nodes["n1"].DrainBootID)

	// 2. Operator permanent drain upgrades an existing boot-scoped drain.
	tbl, err = tbl.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n2",
		Drain:       &drainTrue,
		DrainBootID: "boot-2",
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n2"].Drain)
	require.Equal(t, "boot-2", tbl.Nodes["n2"].DrainBootID)

	tbl, err = tbl.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n2",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n2"].Drain)
	require.Empty(t, tbl.Nodes["n2"].DrainBootID)

	// Upgraded permanent drain survives restart as boot-2b.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2b", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, tbl.Nodes["n2"].Drain)
	require.Empty(t, tbl.Nodes["n2"].DrainBootID)
}

func TestTableDrainRegisterClearsBootScopedWhenOldBootIDEmpty(t *testing.T) {
	base := NewTable()
	var err error
	base, err = base.Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "", Voter: true},
			{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	drainTrue := true

	// Boot-scoped drain applied before the node ever registered a BootID.
	drained, err := base.Apply(Command{
		Type:        CmdSetNodeDegraded,
		NodeID:      "n1",
		Drain:       &drainTrue,
		DrainBootID: "boot-1",
	})
	require.NoError(t, err)
	require.True(t, drained.Nodes["n1"].Drain)
	require.Equal(t, "boot-1", drained.Nodes["n1"].DrainBootID)

	// Registering the same boot ID keeps the boot-scoped drain active.
	sameBoot, err := drained.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, sameBoot.Nodes["n1"].Drain)
	require.Equal(t, "boot-1", sameBoot.Nodes["n1"].DrainBootID)

	// Registering a fresh boot ID clears the boot-scoped drain even though old.BootID was empty.
	freshBoot, err := drained.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "boot-2", Voter: true},
	})
	require.NoError(t, err)
	require.False(t, freshBoot.Nodes["n1"].Drain)
	require.Empty(t, freshBoot.Nodes["n1"].DrainBootID)

	// Operator permanent drain with empty old.BootID still survives registration.
	opDrained, err := base.Apply(Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "n2",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	opReg, err := opDrained.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
	})
	require.NoError(t, err)
	require.True(t, opReg.Nodes["n2"].Drain)
	require.Empty(t, opReg.Nodes["n2"].DrainBootID)
}
