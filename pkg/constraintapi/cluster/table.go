package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
)

// ErrRejected is returned by Apply when a command does not fit the table.
// the table is unchanged.
var ErrRejected = errors.New("cluster: command rejected")

// ErrRemoved is returned to a node that was replaced.  it wraps ErrRejected.
// the node has no shard any more and its name is never used again, so it
// must stop.
var ErrRemoved = fmt.Errorf("%w: the node was replaced", ErrRejected)

// NodeInfo is what the table knows about one node.
type NodeInfo struct {
	Addr string
	// BootID is drawn at every process start.  a change of it tells the
	// table that the node lost its memory.
	BootID string
	// Voter is true when the node must have a vote in the coordinator.  a
	// node that replaces a voter gets it.  false says nothing about the
	// vote of a node.
	Voter bool `json:",omitempty"`
	// Protocols is the protocol versions the node speaks.  a node or a
	// client checks them before it opens a stream to this node.
	Protocols ProtocolRange `json:",omitzero"`
}

// ShardRow is the table's record of one shard.
type ShardRow struct {
	// Nonce is in every lease ID of this shard.
	Nonce uint32
	// Epoch increases on every change to this row.
	Epoch uint64
	// Term increases when Primary changes.
	Term uint64
	// Primary is empty when the shard has none.
	Primary  string
	Replicas []string
	// InSync lists the replicas that have every answered write.  only a
	// member of it can become primary.
	InSync []string
}

// Table is the shard table.  it is a pure state machine with no clock and no
// randomness, so every copy that applies the same commands is equal.
type Table struct {
	// Version increases on every applied command.
	Version uint64
	RF      int
	// NextNonce is the next shard nonce.  a nonce is never issued twice.
	NextNonce uint32
	Nodes     map[string]NodeInfo
	// Removed has every node that was replaced, and the node that took its
	// place.  a removed node cannot register again.
	Removed map[string]string `json:",omitempty"`
	// Shards is empty until Init.
	Shards []ShardRow
	// Protocol is the active protocol version.  every node in Nodes speaks
	// it, and no command of a newer version enters the Raft log.  it never
	// goes down.  zero is version 1.
	Protocol int `json:",omitempty"`
}

// ActiveProtocol returns the active protocol version.
func (t *Table) ActiveProtocol() int {
	return max(t.Protocol, 1)
}

// Command is one change to the table.
type Command interface {
	kind() string
	apply(t *Table) error
}

// Init creates the shards.  shard i gets the replicas Nodes[(i+j) % len(Nodes)]
// for j below RF, the first as primary, all in sync.
type Init struct {
	Shards int
	RF     int
	Nodes  []string
}

// RegisterNode adds a node or updates its address.  a boot ID that differs
// from the stored one removes the node from every in-sync set and every
// primary seat.
type RegisterNode struct {
	ID     string
	Addr   string
	BootID string
	// Protocols must include the active protocol version, or the table
	// refuses the node with ErrUnsupportedProtocol.
	Protocols ProtocolRange `json:",omitzero"`
}

// ShrinkInSync removes a node that is not the primary from the in-sync set.
type ShrinkInSync struct {
	Shard int
	Epoch uint64
	Node  string
}

// ExpandInSync adds a replica to the in-sync set.
type ExpandInSync struct {
	Shard int
	Epoch uint64
	Node  string
}

// ElectPrimary makes an in-sync member the primary.
type ElectPrimary struct {
	Shard int
	Epoch uint64
	Node  string
}

// MovePrimary makes an in-sync member the primary and removes the old
// primary from the in-sync set.
type MovePrimary struct {
	Shard int
	Epoch uint64
	Node  string
}

// ReplaceNode gives every replica seat of Old to New and removes Old from
// the table.  Old must be out of every in-sync set, so the command loses no
// record.  New must be registered.  New starts outside the in-sync sets and
// joins them by state transfer.  Voter says that Old had a vote in the
// coordinator, and New gets it.  a node that Recover removed still has its
// seats, and this command gives them to New.
type ReplaceNode struct {
	Old   string
	New   string
	Voter bool
}

// Recover makes Node the primary and the only in-sync member of every shard,
// and removes every other node.  an operator sends it after the coordinator
// lost the voters it needs to elect a leader.  Node must be in sync on every
// shard, so no write answered at level all is lost.  the removed nodes keep
// their seats until ReplaceNode gives them to other nodes.
type Recover struct {
	Node string
}

// SetProtocol raises the active protocol version to Version.  every node in
// the table must speak Version.  after it a node that does not speak Version
// cannot register.
type SetProtocol struct {
	Version int
}

func (Init) kind() string         { return "init" }
func (RegisterNode) kind() string { return "register_node" }
func (ShrinkInSync) kind() string { return "shrink_in_sync" }
func (ExpandInSync) kind() string { return "expand_in_sync" }
func (ElectPrimary) kind() string { return "elect_primary" }
func (MovePrimary) kind() string  { return "move_primary" }
func (ReplaceNode) kind() string  { return "replace_node" }
func (Recover) kind() string      { return "recover" }
func (SetProtocol) kind() string  { return "set_protocol" }

func (c Init) apply(t *Table) error         { return t.init(c) }
func (c RegisterNode) apply(t *Table) error { return t.registerNode(c) }
func (c ShrinkInSync) apply(t *Table) error { return t.shrinkInSync(c) }
func (c ExpandInSync) apply(t *Table) error { return t.expandInSync(c) }
func (c ReplaceNode) apply(t *Table) error  { return t.replaceNode(c) }
func (c Recover) apply(t *Table) error      { return t.recover(c) }
func (c SetProtocol) apply(t *Table) error  { return t.setProtocol(c) }

func (c ElectPrimary) apply(t *Table) error {
	return t.electPrimary(c.Shard, c.Epoch, c.Node, false)
}

func (c MovePrimary) apply(t *Table) error {
	return t.electPrimary(c.Shard, c.Epoch, c.Node, true)
}

// commandType is how DecodeCommand reads one command kind.  version is the
// protocol version that introduced the kind.
type commandType struct {
	version int
	decode  func(b []byte) (Command, error)
}

// commandTypes is written only by init functions.
var commandTypes = map[string]commandType{}

// registerCommand makes one command kind known to DecodeCommand.  a binary
// keeps every kind it ever registered, because a node that joins replays
// the Raft log from the last snapshot.
func registerCommand[C Command](version int) {
	var zero C
	commandTypes[zero.kind()] = commandType{
		version: version,
		decode:  decodeCommand[C],
	}
}

func init() {
	registerCommand[Init](1)
	registerCommand[RegisterNode](1)
	registerCommand[ShrinkInSync](1)
	registerCommand[ExpandInSync](1)
	registerCommand[ElectPrimary](1)
	registerCommand[MovePrimary](1)
	registerCommand[ReplaceNode](1)
	registerCommand[Recover](1)
	registerCommand[SetProtocol](1)
}

// CommandKind returns the type tag of a command, such as "elect_primary".
func CommandKind(cmd Command) string {
	return cmd.kind()
}

// CommandVersion returns the protocol version that introduced the kind of
// cmd.
func CommandVersion(cmd Command) int {
	return commandTypes[cmd.kind()].version
}

type commandEnvelope struct {
	Type string          `json:"type"`
	Cmd  json.RawMessage `json:"cmd"`
}

// EncodeCommand returns the JSON form of a command with its type tag.
func EncodeCommand(cmd Command) ([]byte, error) {
	body, err := json.Marshal(cmd)
	if err != nil {
		return nil, err
	}
	return json.Marshal(commandEnvelope{
		Type: cmd.kind(),
		Cmd:  body,
	})
}

// DecodeCommand reads what EncodeCommand wrote.  an unknown kind and a
// field that the kind does not have are errors.  a node that applied the
// command without the field would have a table that differs from the
// others.
func DecodeCommand(b []byte) (Command, error) {
	var env commandEnvelope
	if err := decodeStrict(b, &env); err != nil {
		return nil, fmt.Errorf("cluster: decode command: %w", err)
	}
	ct, ok := commandTypes[env.Type]
	if !ok {
		return nil, fmt.Errorf("cluster: unknown command type %q", env.Type)
	}
	return ct.decode(env.Cmd)
}

func decodeCommand[C Command](b []byte) (Command, error) {
	var c C
	if err := decodeStrict(b, &c); err != nil {
		return nil, fmt.Errorf("cluster: decode command %s: %w", c.kind(), err)
	}
	return c, nil
}

// DecodeTable reads the JSON of a table.  a field that the table does not
// have is an error for the same reason as in DecodeCommand.
func DecodeTable(b []byte) (*Table, error) {
	t := &Table{}
	if err := decodeStrict(b, t); err != nil {
		return nil, fmt.Errorf("cluster: decode table: %w", err)
	}
	return t, nil
}

// decodeStrict is json.Unmarshal that fails on an unknown field and on
// bytes after the value.
func decodeStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("bytes after the value")
	}
	return nil
}

// Clone returns a deep copy.
func (t *Table) Clone() *Table {
	c := *t
	c.Nodes = maps.Clone(t.Nodes)
	c.Removed = maps.Clone(t.Removed)
	c.Shards = slices.Clone(t.Shards)
	for i := range c.Shards {
		c.Shards[i].Replicas = slices.Clone(c.Shards[i].Replicas)
		c.Shards[i].InSync = slices.Clone(c.Shards[i].InSync)
	}
	return &c
}

// ShardOf returns the shard of an account.  it returns -1 before Init.
func (t *Table) ShardOf(accountID uuid.UUID) int {
	if len(t.Shards) == 0 {
		return -1
	}
	return int(xxhash.Sum64(accountID[:]) % uint64(len(t.Shards)))
}

// Apply runs one command.  an error that wraps ErrRejected leaves the table
// unchanged.
func (t *Table) Apply(cmd Command) error {
	// Apply takes commands by value, as DecodeCommand returns them.
	if cmd == nil || reflect.TypeOf(cmd).Kind() == reflect.Pointer {
		return rejectf("unknown command %T", cmd)
	}
	if err := t.CheckProtocol(cmd); err != nil {
		return err
	}
	if err := cmd.apply(t); err != nil {
		return err
	}
	t.Version++
	return nil
}

// CheckProtocol returns an error that wraps ErrRejected when the kind of cmd
// is newer than the active protocol version.  a node that speaks only the
// active version cannot read such a command, so the command must not enter
// the Raft log.
func (t *Table) CheckProtocol(cmd Command) error {
	if v := CommandVersion(cmd); v > t.ActiveProtocol() {
		return rejectf("command %s is from protocol version %d and the cluster uses version %d", cmd.kind(), v, t.ActiveProtocol())
	}
	return nil
}

func rejectf(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRejected}, a...)...)
}

// nonce issues the next shard nonce.  the first one is 1, so a nonce of 0
// always means that none was set.
func (t *Table) nonce() uint32 {
	if t.NextNonce == 0 {
		t.NextNonce = 1
	}
	n := t.NextNonce
	t.NextNonce++
	return n
}

func (t *Table) init(c Init) error {
	if len(t.Shards) > 0 {
		return rejectf("the table already has shards")
	}
	if c.Shards < 1 {
		return rejectf("shard count %d", c.Shards)
	}
	if c.RF < 1 || c.RF > len(c.Nodes) {
		return rejectf("RF %d with %d nodes", c.RF, len(c.Nodes))
	}
	seen := make(map[string]bool, len(c.Nodes))
	for _, n := range c.Nodes {
		if n == "" || seen[n] {
			return rejectf("node %q is empty or listed twice", n)
		}
		seen[n] = true
	}

	t.RF = c.RF
	t.Shards = make([]ShardRow, c.Shards)
	for i := range t.Shards {
		replicas := make([]string, c.RF)
		for j := range replicas {
			replicas[j] = c.Nodes[(i+j)%len(c.Nodes)]
		}
		t.Shards[i] = ShardRow{
			Nonce:    t.nonce(),
			Epoch:    1,
			Term:     1,
			Primary:  replicas[0],
			Replicas: replicas,
			InSync:   slices.Clone(replicas),
		}
	}
	return nil
}

func (t *Table) registerNode(c RegisterNode) error {
	if c.ID == "" || c.BootID == "" {
		return rejectf("node ID or boot ID is empty")
	}
	if by, ok := t.Removed[c.ID]; ok {
		return fmt.Errorf("%w by node %q", ErrRemoved, by)
	}
	if !c.Protocols.Speaks(t.ActiveProtocol()) {
		return fmt.Errorf("%w.  node %q speaks protocol versions %s and the cluster uses version %d", ErrUnsupportedProtocol, c.ID, c.Protocols, t.ActiveProtocol())
	}
	old, known := t.Nodes[c.ID]
	if t.Nodes == nil {
		t.Nodes = map[string]NodeInfo{}
	}
	t.Nodes[c.ID] = NodeInfo{
		Addr:      c.Addr,
		BootID:    c.BootID,
		Voter:     old.Voter,
		Protocols: c.Protocols,
	}
	if !known || old.BootID == c.BootID {
		return nil
	}

	// the process restarted.  it acknowledged records that it no longer
	// has, so it cannot stay in an in-sync set or stay primary.
	for i := range t.Shards {
		row := &t.Shards[i]
		if !slices.Contains(row.InSync, c.ID) {
			continue
		}
		row.InSync = without(row.InSync, c.ID)
		row.Epoch++
		wasPrimary := row.Primary == c.ID
		if wasPrimary {
			row.Primary = ""
		}
		if len(row.InSync) == 0 {
			// no copy with every answered write is left.  the shard
			// starts empty on this node, and the new nonce makes every
			// older lease ID read as foreign.
			row.Primary = c.ID
			row.InSync = []string{c.ID}
			row.Nonce = t.nonce()
		}
		if wasPrimary || row.Primary == c.ID {
			row.Term++
		}
	}
	return nil
}

func (t *Table) replaceNode(c ReplaceNode) error {
	if c.Old == "" || c.New == "" || c.Old == c.New {
		return rejectf("replace node %q by node %q", c.Old, c.New)
	}
	if by, ok := t.Removed[c.Old]; ok && !t.seated(c.Old) {
		if by != c.New {
			return rejectf("node %q was replaced by node %q", c.Old, by)
		}
		// the same command again changes nothing.
		return nil
	}
	info, ok := t.Nodes[c.New]
	if !ok {
		return rejectf("node %q is not registered", c.New)
	}
	_, known := t.Nodes[c.Old]
	for i := range t.Shards {
		row := &t.Shards[i]
		if !slices.Contains(row.Replicas, c.Old) {
			continue
		}
		known = true
		if slices.Contains(row.InSync, c.Old) {
			return rejectf("node %q is in sync on shard %d", c.Old, i)
		}
		if slices.Contains(row.Replicas, c.New) {
			return rejectf("node %q is already a replica of shard %d", c.New, i)
		}
	}
	if !known {
		return rejectf("no node %q", c.Old)
	}

	for i := range t.Shards {
		row := &t.Shards[i]
		if j := slices.Index(row.Replicas, c.Old); j >= 0 {
			row.Replicas[j] = c.New
			row.Epoch++
		}
	}
	delete(t.Nodes, c.Old)
	if t.Removed == nil {
		t.Removed = map[string]string{}
	}
	t.Removed[c.Old] = c.New
	info.Voter = info.Voter || c.Voter
	t.Nodes[c.New] = info
	return nil
}

// seated reports whether node is a replica of a shard.
func (t *Table) seated(node string) bool {
	for _, row := range t.Shards {
		if slices.Contains(row.Replicas, node) {
			return true
		}
	}
	return false
}

func (t *Table) recover(c Recover) error {
	if _, ok := t.Nodes[c.Node]; !ok {
		return rejectf("node %q is not registered", c.Node)
	}
	var behind []string
	for i, row := range t.Shards {
		if !slices.Contains(row.InSync, c.Node) {
			behind = append(behind, strconv.Itoa(i))
		}
	}
	if len(behind) > 0 {
		return rejectf("node %q is not in sync on shards %s", c.Node, strings.Join(behind, ", "))
	}
	for i := range t.Shards {
		row := &t.Shards[i]
		row.Primary = c.Node
		row.InSync = []string{c.Node}
		row.Term++
		row.Epoch++
	}
	if t.Removed == nil {
		t.Removed = map[string]string{}
	}
	for n := range t.Nodes {
		if n != c.Node {
			t.Removed[n] = c.Node
			delete(t.Nodes, n)
		}
	}
	return nil
}

func (t *Table) setProtocol(c SetProtocol) error {
	if c.Version <= t.ActiveProtocol() {
		return rejectf("protocol version %d is not above the active version %d", c.Version, t.ActiveProtocol())
	}
	for _, id := range slices.Sorted(maps.Keys(t.Nodes)) {
		if r := t.Nodes[id].Protocols; !r.Speaks(c.Version) {
			return rejectf("node %q speaks protocol versions %s, not %d", id, r, c.Version)
		}
	}
	t.Protocol = c.Version
	return nil
}

func (t *Table) shrinkInSync(c ShrinkInSync) error {
	row, err := t.row(c.Shard, c.Epoch)
	if err != nil {
		return err
	}
	if c.Node == row.Primary {
		return rejectf("node %q is the primary of shard %d", c.Node, c.Shard)
	}
	if !slices.Contains(row.InSync, c.Node) {
		return rejectf("node %q is not in sync on shard %d", c.Node, c.Shard)
	}
	if len(row.InSync) == 1 {
		return rejectf("node %q is the last in-sync member of shard %d", c.Node, c.Shard)
	}
	row.InSync = without(row.InSync, c.Node)
	row.Epoch++
	return nil
}

func (t *Table) expandInSync(c ExpandInSync) error {
	row, err := t.row(c.Shard, c.Epoch)
	if err != nil {
		return err
	}
	if _, ok := t.Removed[c.Node]; ok {
		return rejectf("node %q was removed", c.Node)
	}
	if _, ok := t.Nodes[c.Node]; !ok {
		return rejectf("node %q is not registered", c.Node)
	}
	if !slices.Contains(row.Replicas, c.Node) {
		return rejectf("node %q is not a replica of shard %d", c.Node, c.Shard)
	}
	if slices.Contains(row.InSync, c.Node) {
		return rejectf("node %q is already in sync on shard %d", c.Node, c.Shard)
	}
	row.InSync = append(row.InSync, c.Node)
	row.Epoch++
	return nil
}

func (t *Table) electPrimary(shard int, epoch uint64, node string, dropOld bool) error {
	row, err := t.row(shard, epoch)
	if err != nil {
		return err
	}
	if !slices.Contains(row.InSync, node) {
		return rejectf("node %q is not in sync on shard %d", node, shard)
	}
	if node == row.Primary {
		return rejectf("node %q is already the primary of shard %d", node, shard)
	}
	if dropOld && row.Primary != "" {
		row.InSync = without(row.InSync, row.Primary)
	}
	row.Primary = node
	row.Term++
	row.Epoch++
	return nil
}

// row returns the shard's row if it is at the epoch the command read.
func (t *Table) row(shard int, epoch uint64) (*ShardRow, error) {
	if shard < 0 || shard >= len(t.Shards) {
		return nil, rejectf("no shard %d", shard)
	}
	row := &t.Shards[shard]
	if row.Epoch != epoch {
		return nil, rejectf("shard %d is at epoch %d, not %d", shard, row.Epoch, epoch)
	}
	return row, nil
}

// without returns a new slice with every element but node, in order.
func without(s []string, node string) []string {
	out := make([]string, 0, len(s))
	for _, n := range s {
		if n != node {
			out = append(out, n)
		}
	}
	return out
}
