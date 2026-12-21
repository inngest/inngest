package statestore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/urfave/cli/v3"
)

const defaultAddEpochLead = 2 * time.Minute

func adminCommand() *cli.Command {
	return &cli.Command{
		Name:  "admin",
		Usage: "Run cluster administration commands.",
		Flags: []cli.Flag{
			timeoutFlag(30 * time.Second),
		},
		Commands: []*cli.Command{
			adminPrepareRestartCommand(),
			adminDrainCommand(),
			adminTransferPrimaryCommand(),
			adminMoveShardCommand(),
			adminMovePartitionCommand(),
			adminForceRemoveMemberCommand(),
			adminForceElectCommand(),
			adminAddEpochCommand(),
			adminRemoveNodeCommand(),
			adminClearDegradedCommand(),
		},
	}
}

func adminPrepareRestartCommand() *cli.Command {
	return &cli.Command{
		Name:  "prepare-restart",
		Usage: "Checkpoint a node while it continues serving traffic. The server allows up to one minute.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "node", Usage: "Node ID to checkpoint (required)."},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 0 {
				return cli.Exit("unexpected positional arguments", 2)
			}
			id, err := requireStringFlag(cmd, "node")
			if err != nil {
				return err
			}
			cl, _, err := targetClient(cmd)
			if err != nil {
				return err
			}
			defer cl.Close()
			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			result, err := cl.PrepareForRestart(ctx, id)
			if err != nil {
				return err
			}
			if asJSON(cmd) {
				return json.NewEncoder(outWriter(cmd)).Encode(result)
			}
			_, err = fmt.Fprintf(outWriter(cmd), "node %s    shards %d    covered %d    skipped %d    pending %d    failed %d\n",
				result.NodeID, result.Shards, result.Covered, result.Skipped, result.Pending, result.Failed)
			return err
		},
	}
}

func adminDrainCommand() *cli.Command {
	type drainReq struct {
		nodeID string
		drain  bool
	}
	return &cli.Command{
		Name:  "drain",
		Usage: "Set or clear the drain flag on a cluster node.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "node",
				Usage: "Node ID to drain or undrain (required).",
			},
			&cli.BoolFlag{
				Name:  "clear",
				Usage: "Clear the node's drain flag instead of setting it.",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (drainReq, error) {
				nodeID, err := requireStringFlag(cmd, "node")
				if err != nil {
					return drainReq{}, err
				}
				return drainReq{
					nodeID: nodeID,
					drain:  !cmd.Bool("clear"),
				}, nil
			},
			func(ctx context.Context, cl *admin.Client, req drainReq) (*cluster.Table, error) {
				return cl.DrainNode(ctx, req.nodeID, req.drain)
			},
			func(w io.Writer, tbl *cluster.Table, req drainReq) error {
				drain := req.drain
				var version uint64
				if tbl != nil {
					version = tbl.Version
					if row, ok := tbl.Node(req.nodeID); ok {
						drain = row.Drain
					}
				}
				_, err := fmt.Fprintf(w, "node:           %s\ndrain:          %s\ntable version:  %d\n",
					req.nodeID, boolYesNo(drain), version)
				return err
			},
		),
	}
}

func adminTransferPrimaryCommand() *cli.Command {
	type transferReq struct {
		shardID uint32
		to      string
	}
	return &cli.Command{
		Name:  "transfer-primary",
		Usage: "Transfer primary ownership of a shard to an in-sync replica.",
		Flags: []cli.Flag{
			&cli.UintFlag{
				Name:  "shard",
				Usage: "Shard ID to transfer (required).",
			},
			&cli.StringFlag{
				Name:  "to",
				Usage: "Target node ID to promote to primary (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (transferReq, error) {
				shardID, err := requireShardFlag(cmd)
				if err != nil {
					return transferReq{}, err
				}
				to, err := requireStringFlag(cmd, "to")
				if err != nil {
					return transferReq{}, err
				}
				return transferReq{shardID: shardID, to: to}, nil
			},
			func(ctx context.Context, cl *admin.Client, req transferReq) (*cluster.Table, error) {
				return cl.TransferPrimary(ctx, req.shardID, req.to)
			},
			func(w io.Writer, tbl *cluster.Table, req transferReq) error {
				return renderAdminShardResult(w, tbl, req.shardID, false)
			},
		),
	}
}

func adminMoveShardCommand() *cli.Command {
	type moveReq struct {
		shardID uint32
		from    string
		to      string
	}
	return &cli.Command{
		Name:  "move-shard",
		Usage: "Move a shard replica from one node to another without dipping replication factor.",
		Flags: []cli.Flag{
			&cli.UintFlag{
				Name:  "shard",
				Usage: "Shard ID to move (required).",
			},
			&cli.StringFlag{
				Name:  "from",
				Usage: "Source node ID currently hosting a replica (required).",
			},
			&cli.StringFlag{
				Name:  "to",
				Usage: "Destination node ID to receive the replica (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (moveReq, error) {
				shardID, err := requireShardFlag(cmd)
				if err != nil {
					return moveReq{}, err
				}
				from, err := requireStringFlag(cmd, "from")
				if err != nil {
					return moveReq{}, err
				}
				to, err := requireStringFlag(cmd, "to")
				if err != nil {
					return moveReq{}, err
				}
				if from == to {
					return moveReq{}, cli.Exit("--from and --to must be different nodes", 2)
				}
				return moveReq{shardID: shardID, from: from, to: to}, nil
			},
			func(ctx context.Context, cl *admin.Client, req moveReq) (*cluster.Table, error) {
				return cl.MoveShard(ctx, req.shardID, req.from, req.to)
			},
			func(w io.Writer, tbl *cluster.Table, req moveReq) error {
				return renderAdminShardResult(w, tbl, req.shardID, false)
			},
		),
	}
}

func adminMovePartitionCommand() *cli.Command {
	type movePartReq struct {
		partitionID   partition.PartitionID
		targetGroupID uint32
	}
	return &cli.Command{
		Name:  "move-partition",
		Usage: "Initiate a live migration of a KV partition to another KV replication group.",
		Flags: []cli.Flag{
			&cli.Uint64Flag{
				Name:  "partition",
				Usage: "Partition ID to migrate (required).",
			},
			&cli.UintFlag{
				Name:  "to-group",
				Usage: "Target KV replication group (shard) ID (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (movePartReq, error) {
				partID, err := requirePositiveUint64Flag(cmd, "partition")
				if err != nil {
					return movePartReq{}, err
				}
				targetGroupID, err := requirePositiveUint32Flag(cmd, "to-group")
				if err != nil {
					return movePartReq{}, err
				}
				return movePartReq{
					partitionID:   partition.PartitionID(partID),
					targetGroupID: targetGroupID,
				}, nil
			},
			func(ctx context.Context, cl *admin.Client, req movePartReq) (*cluster.Table, error) {
				return cl.MovePartition(ctx, req.partitionID, req.targetGroupID)
			},
			func(w io.Writer, tbl *cluster.Table, req movePartReq) error {
				return renderAdminPartitionResult(w, tbl, req.partitionID, req.targetGroupID)
			},
		),
	}
}

func adminForceRemoveMemberCommand() *cli.Command {
	type removeMemberReq struct {
		shardID uint32
		nodeID  string
	}
	return &cli.Command{
		Name:  "force-remove-member",
		Usage: "Forcibly remove a dead non-primary member from a shard's in-sync set.",
		Flags: []cli.Flag{
			&cli.UintFlag{
				Name:  "shard",
				Usage: "Shard ID to modify (required).",
			},
			&cli.StringFlag{
				Name:  "node",
				Usage: "Non-primary node ID to remove from the shard's in-sync set (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (removeMemberReq, error) {
				shardID, err := requireShardFlag(cmd)
				if err != nil {
					return removeMemberReq{}, err
				}
				nodeID, err := requireStringFlag(cmd, "node")
				if err != nil {
					return removeMemberReq{}, err
				}
				return removeMemberReq{shardID: shardID, nodeID: nodeID}, nil
			},
			func(ctx context.Context, cl *admin.Client, req removeMemberReq) (*cluster.Table, error) {
				return cl.ForceRemoveMember(ctx, req.shardID, req.nodeID)
			},
			func(w io.Writer, tbl *cluster.Table, req removeMemberReq) error {
				return renderAdminShardResult(w, tbl, req.shardID, false)
			},
		),
	}
}

func adminForceElectCommand() *cli.Command {
	type forceElectReq struct {
		shardID       uint32
		nodeID        string
		allowDataLoss bool
	}
	return &cli.Command{
		Name:  "force-elect",
		Usage: "Forcibly elect a replica as primary for a shard.",
		Flags: []cli.Flag{
			&cli.UintFlag{
				Name:  "shard",
				Usage: "Shard ID to elect a primary for (required).",
			},
			&cli.StringFlag{
				Name:  "node",
				Usage: "Candidate node ID to elect as primary (required).",
			},
			&cli.BoolFlag{
				Name:  "allow-data-loss",
				Usage: "Allow electing an out-of-sync replica, explicitly permitting data loss.",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (forceElectReq, error) {
				shardID, err := requireShardFlag(cmd)
				if err != nil {
					return forceElectReq{}, err
				}
				nodeID, err := requireStringFlag(cmd, "node")
				if err != nil {
					return forceElectReq{}, err
				}
				return forceElectReq{
					shardID:       shardID,
					nodeID:        nodeID,
					allowDataLoss: cmd.Bool("allow-data-loss"),
				}, nil
			},
			func(ctx context.Context, cl *admin.Client, req forceElectReq) (*cluster.Table, error) {
				if req.allowDataLoss {
					return cl.ForceElectAllowDataLoss(ctx, req.shardID, req.nodeID)
				}
				return cl.ForceElect(ctx, req.shardID, req.nodeID)
			},
			func(w io.Writer, tbl *cluster.Table, req forceElectReq) error {
				return renderAdminShardResult(w, tbl, req.shardID, req.allowDataLoss)
			},
		),
	}
}

func adminAddEpochCommand() *cli.Command {
	type addEpochReq struct {
		startMS int64
		shards  []cluster.WeightedShard
	}
	return &cli.Command{
		Name:  "add-epoch",
		Usage: "Schedule a new future run-shard placement epoch.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "shards",
				Usage: "Comma-separated shard IDs or shard:weight pairs (e.g. \"1,2,3\" or \"1:100,2:200\"; default weight 1) (required).",
			},
			&cli.Int64Flag{
				Name:  "start-ms",
				Usage: "Epoch start timestamp in Unix milliseconds (mutually exclusive with --lead).",
			},
			&cli.DurationFlag{
				Name:  "lead",
				Value: defaultAddEpochLead,
				Usage: "Lead time from now for the epoch start timestamp when --start-ms is not set.",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (addEpochReq, error) {
				rawShards, err := requireStringFlag(cmd, "shards")
				if err != nil {
					return addEpochReq{}, err
				}
				shards, err := parseWeightedShards(rawShards)
				if err != nil {
					return addEpochReq{}, cli.Exit(err.Error(), 2)
				}
				hasStartMS := cmd.IsSet("start-ms")
				hasLead := cmd.IsSet("lead")
				if hasStartMS && hasLead {
					return addEpochReq{}, cli.Exit("set either --start-ms or --lead, not both", 2)
				}
				var startMS int64
				if hasStartMS {
					startMS = cmd.Int64("start-ms")
					if startMS <= 0 {
						return addEpochReq{}, cli.Exit("--start-ms must be > 0", 2)
					}
				} else {
					lead := cmd.Duration("lead")
					if lead <= 0 {
						return addEpochReq{}, cli.Exit("--lead must be > 0", 2)
					}
					startMS = time.Now().Add(lead).UnixMilli()
				}
				return addEpochReq{startMS: startMS, shards: shards}, nil
			},
			func(ctx context.Context, cl *admin.Client, req addEpochReq) (*cluster.Table, error) {
				return cl.AddEpoch(ctx, req.startMS, req.shards)
			},
			func(w io.Writer, tbl *cluster.Table, req addEpochReq) error {
				var (
					version uint64
					epochID uint64
					startMS = req.startMS
					shards  = req.shards
				)
				if tbl != nil {
					version = tbl.Version
					for i := len(tbl.Epochs) - 1; i >= 0; i-- {
						if tbl.Epochs[i].StartMS == req.startMS {
							ep := tbl.Epochs[i]
							epochID = ep.EpochID
							startMS = ep.StartMS
							shards = ep.Shards
							break
						}
					}
					if epochID == 0 && len(tbl.Epochs) > 0 {
						ep := tbl.Epochs[len(tbl.Epochs)-1]
						epochID = ep.EpochID
						startMS = ep.StartMS
						shards = ep.Shards
					}
				}
				_, err := fmt.Fprintf(w, "epoch:          %d\nstart:          %d (%s)\nshards:         %s\ntable version:  %d\n",
					epochID,
					startMS,
					time.UnixMilli(startMS).UTC().Format(time.RFC3339),
					formatWeightedShards(shards),
					version,
				)
				return err
			},
		),
	}
}

func adminRemoveNodeCommand() *cli.Command {
	type removeNodeReq struct {
		nodeID string
	}
	return &cli.Command{
		Name:  "remove-node",
		Usage: "Mark an empty node as removed in the cluster routing table.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "node",
				Usage: "Node ID to mark as removed (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (removeNodeReq, error) {
				nodeID, err := requireStringFlag(cmd, "node")
				if err != nil {
					return removeNodeReq{}, err
				}
				return removeNodeReq{nodeID: nodeID}, nil
			},
			func(ctx context.Context, cl *admin.Client, req removeNodeReq) (*cluster.Table, error) {
				return cl.RemoveNode(ctx, req.nodeID)
			},
			func(w io.Writer, tbl *cluster.Table, req removeNodeReq) error {
				removed := true
				var version uint64
				if tbl != nil {
					version = tbl.Version
					if row, ok := tbl.Node(req.nodeID); ok {
						removed = row.Removed
					}
				}
				_, err := fmt.Fprintf(w, "node:           %s\nremoved:        %s\ntable version:  %d\n",
					req.nodeID, boolYesNo(removed), version)
				return err
			},
		),
	}
}

func adminClearDegradedCommand() *cli.Command {
	type clearDegradedReq struct {
		nodeID string
	}
	return &cli.Command{
		Name:  "clear-degraded",
		Usage: "Clear the degraded flag on a cluster node.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "node",
				Usage: "Node ID whose degraded flag should be cleared (required).",
			},
		},
		Action: adminControlAction(
			func(cmd *cli.Command) (clearDegradedReq, error) {
				nodeID, err := requireStringFlag(cmd, "node")
				if err != nil {
					return clearDegradedReq{}, err
				}
				return clearDegradedReq{nodeID: nodeID}, nil
			},
			func(ctx context.Context, cl *admin.Client, req clearDegradedReq) (*cluster.Table, error) {
				return cl.ClearNodeDegraded(ctx, req.nodeID)
			},
			func(w io.Writer, tbl *cluster.Table, req clearDegradedReq) error {
				var (
					degraded bool
					drain    bool
					version  uint64
				)
				if tbl != nil {
					version = tbl.Version
					if row, ok := tbl.Node(req.nodeID); ok {
						degraded = row.Degraded
						drain = row.Drain
					}
				}
				_, err := fmt.Fprintf(w, "node:           %s\ndegraded:       %s\ndrain:          %s\ntable version:  %d\n",
					req.nodeID, boolYesNo(degraded), boolYesNo(drain), version)
				return err
			},
		),
	}
}

func adminControlAction[Req any](
	parse func(*cli.Command) (Req, error),
	exec func(context.Context, *admin.Client, Req) (*cluster.Table, error),
	render func(io.Writer, *cluster.Table, Req) error,
) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		if cmd.Args().Len() > 0 {
			return cli.Exit(fmt.Sprintf("unexpected positional arguments: %s", strings.Join(cmd.Args().Slice(), " ")), 2)
		}
		req, err := parse(cmd)
		if err != nil {
			return err
		}
		cl, _, err := targetClient(cmd)
		if err != nil {
			return err
		}
		defer func() { _ = cl.Close() }()

		callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
		defer cancel()
		tbl, err := exec(callCtx, cl, req)
		if err != nil {
			return err
		}
		if asJSON(cmd) {
			return admin.RenderTable(outWriter(cmd), tbl, true)
		}
		return render(outWriter(cmd), tbl, req)
	}
}

func requireStringFlag(cmd *cli.Command, name string) (string, error) {
	v := strings.TrimSpace(cmd.String(name))
	if v == "" {
		return "", cli.Exit(fmt.Sprintf("--%s is required", name), 2)
	}
	return v, nil
}

func requireShardFlag(cmd *cli.Command) (uint32, error) {
	return requirePositiveUint32Flag(cmd, "shard")
}

func requirePositiveUint32Flag(cmd *cli.Command, name string) (uint32, error) {
	if !cmd.IsSet(name) {
		return 0, cli.Exit(fmt.Sprintf("--%s is required", name), 2)
	}
	v := cmd.Uint(name)
	if v == 0 {
		return 0, cli.Exit(fmt.Sprintf("--%s must be >= 1", name), 2)
	}
	if v > math.MaxUint32 {
		return 0, cli.Exit(fmt.Sprintf("--%s %d exceeds uint32 range", name, v), 2)
	}
	return uint32(v), nil
}

func requirePositiveUint64Flag(cmd *cli.Command, name string) (uint64, error) {
	if !cmd.IsSet(name) {
		return 0, cli.Exit(fmt.Sprintf("--%s is required", name), 2)
	}
	v := cmd.Uint64(name)
	if v == 0 {
		return 0, cli.Exit(fmt.Sprintf("--%s must be >= 1", name), 2)
	}
	return v, nil
}

// parseWeightedShards parses a comma-separated list of shard IDs or
// shardID:weight pairs (e.g. "1,2,3" or "1:100,2:200"). Omitted weights
// default to 1.
func parseWeightedShards(spec string) ([]cluster.WeightedShard, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, fmt.Errorf("--shards is required")
	}
	parts := strings.Split(spec, ",")
	out := make([]cluster.WeightedShard, 0, len(parts))
	seen := make(map[uint32]bool, len(parts))
	for _, raw := range parts {
		item := strings.TrimSpace(raw)
		if item == "" {
			return nil, fmt.Errorf("invalid --shards spec %q: empty entry", spec)
		}
		idPart, weightPart, hasWeight := strings.Cut(item, ":")
		if hasWeight && strings.Contains(weightPart, ":") {
			return nil, fmt.Errorf("invalid --shards entry %q: expected <shard> or <shard>:<weight>", item)
		}
		idStr := strings.TrimSpace(idPart)
		id64, err := strconv.ParseUint(idStr, 10, 32)
		if err != nil || id64 == 0 {
			return nil, fmt.Errorf("invalid --shards entry %q: shard ID must be a positive uint32", item)
		}
		shardID := uint32(id64)
		if seen[shardID] {
			return nil, fmt.Errorf("invalid --shards spec %q: duplicate shard ID %d", spec, shardID)
		}
		seen[shardID] = true

		var weight uint32 = 1
		if hasWeight {
			wStr := strings.TrimSpace(weightPart)
			w64, err := strconv.ParseUint(wStr, 10, 32)
			if err != nil || w64 == 0 {
				return nil, fmt.Errorf("invalid --shards entry %q: weight must be a positive uint32", item)
			}
			weight = uint32(w64)
		}
		out = append(out, cluster.WeightedShard{
			ShardID: shardID,
			Weight:  weight,
		})
	}
	return out, nil
}

func formatWeightedShards(shards []cluster.WeightedShard) string {
	if len(shards) == 0 {
		return "-"
	}
	parts := make([]string, len(shards))
	for i, s := range shards {
		parts[i] = fmt.Sprintf("%d:%d", s.ShardID, s.Weight)
	}
	return strings.Join(parts, ",")
}

func renderAdminShardResult(w io.Writer, tbl *cluster.Table, shardID uint32, allowDataLoss bool) error {
	var version uint64
	if tbl != nil {
		version = tbl.Version
	}
	if tbl == nil {
		_, err := fmt.Fprintf(w, "shard:          %d\ntable version:  %d\n", shardID, version)
		return err
	}
	sr, ok := tbl.Shard(shardID)
	if !ok {
		_, err := fmt.Fprintf(w, "shard:          %d\ntable version:  %d\n", shardID, version)
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "shard:          %d (%s)\n", sr.ShardID, sr.Kind.String())
	fmt.Fprintf(&b, "primary:        %s (term %d, epoch %d)\n", dashIfEmpty(sr.Primary), sr.Term, sr.Epoch)
	fmt.Fprintf(&b, "replicas:       %s\n", dashIfEmpty(strings.Join(sr.Replicas, ",")))
	fmt.Fprintf(&b, "in sync:        %s\n", dashIfEmpty(strings.Join(sr.InSync, ",")))
	if len(sr.Expanding) > 0 {
		fmt.Fprintf(&b, "expanding:      %s\n", strings.Join(sr.Expanding, ","))
	}
	if allowDataLoss {
		fmt.Fprintln(&b, "allow data loss: yes")
	}
	fmt.Fprintf(&b, "table version:  %d\n", version)
	_, err := io.WriteString(w, b.String())
	return err
}

func renderAdminPartitionResult(w io.Writer, tbl *cluster.Table, partID partition.PartitionID, targetGroupID uint32) error {
	var version uint64
	if tbl != nil {
		version = tbl.Version
	}
	if tbl == nil {
		_, err := fmt.Fprintf(w, "partition:      %d\ntarget group:   %d\ntable version:  %d\n", partID, targetGroupID, version)
		return err
	}
	row, ok := tbl.Partition(partID)
	if !ok {
		_, err := fmt.Fprintf(w, "partition:      %d\ntarget group:   %d\ntable version:  %d\n", partID, targetGroupID, version)
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "partition:      %d\n", row.PartitionID)
	fmt.Fprintf(&b, "owner group:    %d (epoch %d, activated=%s)\n", row.OwnerGroupID, row.OwnershipEpoch, boolYesNo(row.OwnerActivated))
	if row.Migration != nil {
		fmt.Fprintf(&b, "migration:      %d -> %d (gen %d, freeze_sent=%s, aborting=%s)\n",
			row.Migration.SrcGroupID, row.Migration.TargetGroupID, row.Migration.TargetGen,
			boolYesNo(row.Migration.FreezeSent), boolYesNo(row.Migration.Aborting))
	} else {
		fmt.Fprintln(&b, "migration:      none")
	}
	fmt.Fprintf(&b, "table version:  %d\n", version)
	_, err := io.WriteString(w, b.String())
	return err
}

func boolYesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
