---------------------------- MODULE RaftMembership ----------------------------
(*
 * the Raft membership layer of the shard table.  the code is discover.go,
 * progress.go, raftcoord.go and voter_autoreplace.go in
 * pkg/statestore/cluster/raftcoord, on top of hashicorp/raft v1.7.3.
 *
 * processes.  each address runs at most one process.  a process has a raft
 * ID, a raft store and a running raft instance.  a process that dies comes
 * back with its raft store, or with an empty raft store.  an in-memory store
 * is always empty after a restart.  an empty store gets a new store
 * generation, on disk and in memory, and the raft ID is the node ID with it.
 * ReuseId TRUE keeps the raft ID instead, and models a store without a
 * generation.
 *
 * raft.  each process keeps its log, its current term and its vote.  every
 * log entry carries the configuration in effect after it.  an entry is a
 * configuration change, the no-op entry of a new leader, or the one data
 * entry.  an election is one step.  the candidate sends RequestVote to the
 * address of each voter of its latest configuration, and the process on
 * that address answers with its own state.  hashicorp/raft checks no target
 * ID, so the candidate counts the vote under the ID that it sent to.  a
 * process with an empty configuration grants any vote.  with CandidateCheck
 * a process refuses a candidate that is no voter of its own latest
 * configuration, as requestVote of v1.7.3 does when the request has the
 * candidate ID.  the rpcGate clears that ID, so CandidateCheck is FALSE in
 * the code.  with PreVote a candidate first needs a majority of pre-votes,
 * and requestPreVote always checks the candidate ID.  the code disables
 * PreVote.  with Sticky a process refuses every vote while it has a leader,
 * and a leader has itself.  a failed election raises the term of the
 * candidate and of each process that takes the request, and a leader that
 * later sends AppendEntries to such a process steps down.  AppendEntries
 * also goes to the address, and the leader counts the answer under the
 * target ID.  a leader that removes a server sends AppendEntries to its
 * address one more time, as startStopReplication of v1.7.3 does, so a live
 * removed process can store the entry that removes it.  the model allows
 * this while the removal is the latest configuration change of the leader.
 * a commit needs the matches of a majority of the voters of the
 * latest configuration of the leader.  a leader takes a configuration
 * change only when its latest configuration and its no-op entry are
 * committed.  checkConfiguration refuses two servers on one address.
 * AddVoter, AddNonvoter and RemoveServer take a prevIndex, and 0 means no
 * check.  a caller waits for the commit of its entry and gets an error when
 * the leader loses its term first.
 *
 * raftcoord.
 *   - raft.NewRaft runs before discovery.  static Peers set Join to the
 *     other peers and BootstrapExpect to the voter count of Peers, so each
 *     process runs discovery.  the discovery configs also check static
 *     Peers.
 *   - rpcGate.  with StartLate a process with an empty store refuses all
 *     raft calls until it bootstraps, a leader accepts its join, or a peer
 *     shows it in a configuration.  VoteRule "memberaddr" is the code.  a
 *     process refuses a vote unless its own ID is in its latest
 *     configuration and no other ID of that configuration has its address.
 *     VoteGate "fresh" is the code.  a process refuses a RequestVote from a
 *     candidate whose log is behind its own log, and its term stays.
 *     VoteGate "member" refuses a candidate that is not in the latest
 *     configuration of the process instead.
 *   - the table.  every log entry carries the addresses whose table row is
 *     Removed.  CmdRemoveNode adds one.  the model reads the table of a
 *     process from the last entry of its log.  the code applies the entry
 *     later, and discoverLoop waits rejoinAfter for that.
 *   - discoverLoop runs while the own latest configuration of the process
 *     does not have its raft ID and the own table has no Removed row for
 *     it.  a process that stores its own removal joins again in the same
 *     life.  discoverOnce probes every other
 *     address.  a probe gets ok from a live process, refused from an empty
 *     address, or a timeout from either.  a reply carries the ID,
 *     InCluster, the latest configuration and the fresh list of the peer.
 *     for a peer in a cluster, bootstrapFromPeer bootstraps the
 *     configuration of the peer when it has the raft ID of the process as a
 *     voter and the store is empty.  otherwise the process asks to join.  a
 *     probe that does not get ok stops the bootstrap and clears the fresh
 *     list.  otherwise the first BootstrapExpect fresh IDs bootstrap when
 *     every one of them reports the same first BootstrapExpect.
 *   - rejoinIfRemoved runs after discoverLoop.  a process with its raft ID
 *     in its own latest configuration, no leader and no Removed row in its
 *     own table probes every other address.  it asks to join when the
 *     latest configuration of a peer in a cluster does not have its raft
 *     ID.
 *   - addJoiningMember refuses a node whose row in the table of the leader
 *     is Removed.
 *   - clusterfx refuses BootstrapExpect > 1 with no Join and no Peers.
 *   - pinConfigIndexLocked commits an AddVoter of the leader itself with
 *     prevIndex 0 and reads the configuration again.  every membership
 *     operation starts with it, and each later raft call passes the index
 *     of the previous entry of the operation.
 *   - addJoiningMember removes an old ID on the Raft address of the joiner
 *     and adds the joiner as a nonvoter.  it refuses a joiner that is a
 *     voter, and it refuses to remove a voter when there are 2 voters.
 *   - the replace loop prunes a dead nonvoter, promotes a live nonvoter
 *     while the voter count is below the target, and replaces a dead voter
 *     with a live nonvoter at the target or more.  bootstrap stores the
 *     target in the table, and every leader reads it.  with StoredTarget
 *     FALSE a process in JoinOnly uses 3.  ReplaceVoter adds the nonvoter,
 *     waits for its catch up, removes the dead voter and promotes the
 *     nonvoter.
 *   - voterOpSem lets one membership operation run on each process.
 *   - every decision is a read step.  every raft call is a separate apply
 *     step, so a leader can lose and win its role between the two.
 *
 * abstractions.  the routing table, leases, AZs and timers are not
 * modelled.  a process has a leader when it got AppendEntries from the
 * leader of its term and that leader still sends them to its address.
 * when the leader stops, the process loses it at once.  a process that a
 * live leader sends to gets AppendEntries before its election timeout.  an
 * election or a failed election that loses this race uses one of the
 * MaxBounces disruptions.  a cut stops all raft calls of one process and
 * uses one disruption.  the replace loop can act at any time after a death,
 * and it takes a cut process as live.  the model knows which processes are
 * live, so a live member that the code takes as dead is not modelled.  an
 * election and an AppendEntries call are one step each.  AppendEntries
 * starts at the last index where the two logs agree.  waitLearnerCaughtUp
 * waits while the learner is live.  a catch up timeout and a leader step
 * down each use one disruption.  rejoinIfRemoved acts at once when the
 * process has no leader.  the operator removes the nodes in RemoveNodes.
 * it proposes CmdRemoveNode, waits for its commit, and then calls
 * RemoveServer for the raft ID on the address of the node.  it never
 * removes the leader, and it never leaves fewer than 2 voters.  no other
 * operator call is modelled.  a failed election and the election after it
 * use two terms, so a liveness config needs MaxTerm of at least
 * 1 + MaxFaults + 2 * MaxBounces.
 *
 * KNOWN LIMITATION: the code disables PreVote, so each failed election
 * raises the term of its candidate.  a voter that the leader replaced while
 * it was down comes back with its raft store, and its own configuration
 * still has it as a voter.  its failed elections raise its term.  the
 * rpcGate keeps the term of each process that stored the removal, because
 * the log of the removed process is behind.  rejoinIfRemoved asks to join,
 * the leader adds it as a nonvoter, and the first AppendEntries makes the
 * leader step down.  the cluster then elects a leader one more time.
 * RaftMembership_OpenRemovedRejoin.cfg shows it.
 *
 * KNOWN LIMITATION: addJoiningMember reads the Removed row of the table
 * once, before it removes the old raft ID of the node and adds the new one.
 * when CmdRemoveNode for that node commits between the read and the add,
 * the leader adds the node back after its removal.
 * RaftMembership_OpenJoinRemoveRace.cfg shows it.
 *
 * configs.
 *   - RaftMembership.cfg, RaftMembership_Liveness.cfg,
 *     RaftMembership_AddressReuse*.cfg and RaftMembership_FiveVoters.cfg
 *     check the code with a disk store.
 *   - RaftMembership_StaticPeersEmptyRestart.cfg and
 *     RaftMembership_InMemoryRestart.cfg check empty restarts with static
 *     Peers and with an in-memory store.
 *   - RaftMembership_PromoteCrash.cfg,
 *     RaftMembership_PrunedNonvoterRestart.cfg,
 *     RaftMembership_PartitionedMember.cfg and
 *     RaftMembership_JoinOnlyTarget.cfg check the vote rule,
 *     rejoinIfRemoved and the stored voter target.
 *   - RaftMembership_RemovedRestart.cfg checks that a process that stored
 *     its removal joins again in the same life.
 *   - RaftMembership_LaggingVoter.cfg checks that a promoted voter wins the
 *     vote of a voter that does not have it in its configuration.
 *   - RaftMembership_OperatorRemove.cfg checks that a node with a Removed
 *     row in the table never joins again when no join of it runs at the
 *     same time as the removal.
 *   - RaftMembership_Discovery*.cfg check a bootstrap of fresh processes.
 *   - each RaftMembership_Bug*.cfg removes one part of the code, and
 *     everystate must find a counterexample.
 *   - RaftMembership_Open*.cfg show the known limitations and fail.
 *   - RaftMembership_Design*.cfg check older designs for the address reuse
 *     loss without bootstrapFromPeer, on the defaults of hashicorp/raft.
 *     F1 refuses a vote unless the voter is in its own latest
 *     configuration.  F2 gives a new raft ID to an empty store.  F3 starts
 *     raft only after the join.  F1F2Join is F1 and F2, and refuses all
 *     raft calls until the join is accepted.
 *
 * run.
 *   everystate -workers 14 -config RaftMembership.cfg RaftMembership.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
    NA,                 \* addresses 1..NA
    MaxGen,             \* the last store generation of a process
    Target,             \* the voter target that bootstrap stores in the table
    Expect,             \* BootstrapExpect
    MaxFaults,          \* process deaths in one behaviour
    MaxBounces,         \* step downs, catch up timeouts, failed elections and
                        \* partitions
    MaxTerm,            \* the largest raft term that is explored
    MaxIdx,             \* the longest log that is explored
    MaxData,            \* data entries that a leader writes, 0 or 1
    OneEntryBatches,    \* AppendEntries can carry one entry of a longer suffix
    StartBootstrapped,  \* addresses 1..Target start as one bootstrapped cluster
    StartDegraded,      \* that cluster has Target - 1 voters and the rest of
                        \* the addresses as nonvoters
    Fresh,              \* addresses that start with an empty raft store
                        \* outside that cluster
    EmptyDisk,          \* a process can come back with an empty raft store
    InMemory,           \* the raft store is in memory, so it is always empty
                        \* after a restart
    ReuseId,            \* a process with an empty store keeps its raft ID
    VoteRule,           \* when a process grants a vote, see VoteAllowed
    StartLate,          \* raft starts after the bootstrap or join decision
    EmptySeeds,         \* each process has no Join and no Peers
    RejectEmptySeeds,   \* clusterfx refuses BootstrapExpect > 1 with no seeds
    DropTimedOutProbes, \* a timed out probe counts as an absent peer
    PrevIndexZero,      \* every raft call passes prevIndex 0
    ReplaceLoop,        \* the leader runs the replace loop
    PeerBoot,           \* discovery runs bootstrapFromPeer
    ProbeFails,         \* a probe can get no ok from a live process
    MinorityFaults,     \* only a voter dies, and a live majority stays
    CandidateCheck,     \* requestVote gets the candidate ID and checks it
    PreVote,            \* a candidate runs a pre-vote round first
    Sticky,             \* requestVote refuses while the process has a leader
    Rejoin,             \* rejoinIfRemoved runs
    RejoinAlways,       \* rejoinIfRemoved also asks when the peer has its ID
    Partitions,         \* one process at a time can lose all raft traffic
    JoinOnly,           \* addresses with no BootstrapExpect and no Peers
    StoredTarget,       \* every leader reads the voter target from the table
    VoteGate,           \* when the rpcGate refuses a candidate, see GateTakes
    RemoveNodes,        \* the addresses that the operator removes
    RemovedRow          \* discovery and joins read the Removed row of the
                        \* table

ASSUME
    /\ NA \in Nat \ {0}
    /\ MaxGen \in Nat
    /\ Target \in Nat \ {0}
    /\ Expect \in Nat
    /\ MaxFaults \in Nat
    /\ MaxBounces \in Nat
    /\ MaxTerm \in Nat \ {0}
    /\ MaxIdx \in Nat \ {0}
    /\ MaxData \in {0, 1}
    /\ OneEntryBatches \in BOOLEAN
    /\ StartBootstrapped \in BOOLEAN
    /\ StartBootstrapped => Target <= NA
    /\ StartDegraded \in BOOLEAN
    /\ StartDegraded => StartBootstrapped /\ Target > 1
    /\ Fresh \subseteq 1..NA
    /\ Fresh /= {} => StartDegraded /\ \A a \in Fresh : a >= Target
    /\ EmptyDisk \in BOOLEAN
    /\ InMemory \in BOOLEAN
    /\ InMemory => EmptyDisk
    /\ ReuseId \in BOOLEAN
    /\ VoteRule \in {"any", "voter", "member", "memberaddr"}
    /\ StartLate \in BOOLEAN
    /\ EmptySeeds \in BOOLEAN
    /\ RejectEmptySeeds \in BOOLEAN
    /\ DropTimedOutProbes \in BOOLEAN
    /\ PrevIndexZero \in BOOLEAN
    /\ ReplaceLoop \in BOOLEAN
    /\ PeerBoot \in BOOLEAN
    /\ ProbeFails \in BOOLEAN
    /\ MinorityFaults \in BOOLEAN
    /\ CandidateCheck \in BOOLEAN
    /\ PreVote \in BOOLEAN
    /\ Sticky \in BOOLEAN
    /\ Rejoin \in BOOLEAN
    /\ RejoinAlways \in BOOLEAN
    /\ Partitions \in BOOLEAN
    /\ JoinOnly \subseteq 1..NA
    /\ StoredTarget \in BOOLEAN
    /\ VoteGate \in {"none", "member", "fresh"}
    /\ RemoveNodes \subseteq 1..NA
    /\ RemovedRow \in BOOLEAN
    /\ Expect > 0 => Target = Expect
    /\ Target >= 2

VARIABLES
    up,        \* a process runs on the address
    gen,       \* the store generation of the process on the address
    rid,       \* the raft ID of the process
    running,   \* the raft instance of the process runs
    log,       \* the raft log of the process
    cur,       \* the current term of the process
    voted,     \* the ID that the process voted for in its current term
    role,      \* follower, candidate or leader
    cidx,      \* the commit index that the process knows
    start,     \* the index of the no-op entry of a leader
    match,     \* the match index of each target ID, as the leader knows it
    heard,     \* the process got AppendEntries from a leader in its term
    view,      \* the fresh list that the process reports to probes
    disc,      \* the decision of the last probe that waits for its second step
    op,        \* the membership operation that the process runs
    cut,       \* the addresses that send and get no raft calls
    committed, \* the entry that a leader committed at each index
    lost,      \* the kinds of committed entries that a leader lost
    everLed,   \* the bootstrap voter sets of the clusters that had a leader
    faults,    \* deaths so far
    bounces,   \* disruptions so far
    data,      \* data entries written so far
    taint,     \* who raised the current term of the process, see Campaign
    marks      \* the events that the properties forbid, see Campaign

procVars == <<up, gen, rid, running>>
raftVars == <<log, cur, voted, role, cidx, start, match, heard>>
discVars == <<view, disc>>
ghostVars == <<committed, lost, everLed, faults, bounces, data, taint, marks>>
vars == <<procVars, raftVars, discVars, op, cut, ghostVars>>

Addr == 1..NA
Gens == 0..MaxGen
Ids == Addr \X Gens
NoId == <<0, 0>>
NoCfg == [v |-> {}, nv |-> {}]
NoDisc == [kind |-> "none", set |-> {}]
NoOp == [kind |-> "none", step |-> "none", term |-> 0, idx |-> 0, at |-> 0,
         who |-> NoId, old |-> NoId]
Kinds == {"c", "n", "d", "t", "x"}
NoEntry == [t |-> 0, v |-> {}, nv |-> {}, k |-> "x", cl |-> {}, g |-> {}]
ZeroMatch == [x \in Ids |-> 0]
Idx == 1..MaxIdx
Taints == {"none", "own", "vote", "member"}
Marks == {"own", "vote", "member", "hit", "win", "rejoin"}

Steps == {"none", "jpin", "jpinw", "jchk", "jrm", "jrmw", "jadd", "jaddw",
          "ppin", "ppinw", "pchk", "padd", "pw",
          "rpin", "rpinw", "rchk", "radd", "raddw", "rcatch", "rrm", "rrmw",
          "rpro", "rprow", "xpin", "xpinw", "xchk", "xrm", "xrmw",
          "trm", "trmw"}

Max(x, y) == IF x > y THEN x ELSE y
Min(x, y) == IF x < y THEN x ELSE y

Servers(c) == c.v \cup c.nv
\* cl is the bootstrap voter set of the cluster of the entry.  it is a ghost
\* field that names the cluster.  g is the set of addresses whose table row
\* is Removed after the entry.
Entry(t, c, k, cl, g) ==
    [t |-> t, v |-> c.v, nv |-> c.nv, k |-> k, cl |-> cl, g |-> g]
CfgOf(e) == [v |-> e.v, nv |-> e.nv]
LogCfg(s) == IF s = <<>> THEN NoCfg ELSE CfgOf(s[Len(s)])
LCfg(a) == LogCfg(log[a])
\* the addresses whose row in the table of the process a is Removed.
Gone(a) == IF log[a] = <<>> THEN {} ELSE log[a][Len(log[a])].g
TableRemoved(a) == RemovedRow /\ a \in Gone(a)
\* the index of the latest configuration change, as hashicorp latestIndex.
LogCI(s) == LET I == {i \in 1..Len(s) : s[i].k = "c"} IN
            IF I = {} THEN 0 ELSE CHOOSE i \in I : \A j \in I : j <= i
LCI(a) == LogCI(log[a])
LastTerm(a) == IF log[a] = <<>> THEN 0 ELSE log[a][Len(log[a])].t
DupAddr(c) == \E x, y \in Servers(c) : x /= y /\ x[1] = y[1]

Live(id) == id[1] \in Addr /\ up[id[1]] /\ running[id[1]] /\ rid[id[1]] = id
InCluster(a) == rid[a] \in Servers(LCfg(a))
IsLdr(a) == up[a] /\ running[a] /\ role[a] = "l"
Cl(a) == IF log[a] = <<>> THEN {} ELSE log[a][1].cl
Stable(a) == LCI(a) <= cidx[a] /\ cidx[a] >= start[a]
UpOthers(a) == {b \in Addr \ {a} : up[b]}

\* ids sort by address and then by generation.
Less(x, y) == x[1] < y[1] \/ (x[1] = y[1] /\ x[2] < y[2])
FirstN(S, n) == {x \in S : Cardinality({y \in S : Less(y, x)}) < n}

NextCfg(c, kind, id) ==
    CASE kind = "addv"  -> [v |-> c.v \cup {id}, nv |-> c.nv \ {id}]
      [] kind = "addnv" -> IF id \in c.v THEN c
                           ELSE [v |-> c.v, nv |-> c.nv \cup {id}]
      [] kind = "rm"    -> [v |-> c.v \ {id}, nv |-> c.nv \ {id}]

\* the voter target of the replace loop on the leader a.  a join-only process
\* uses 3 when it does not read the target from the table.
LTarget(a) == IF StoredTarget \/ a \notin JoinOnly THEN Target ELSE 3

TypeOK ==
    /\ up \in [Addr -> BOOLEAN]
    /\ gen \in [Addr -> Gens]
    /\ rid \in [Addr -> Ids]
    /\ running \in [Addr -> BOOLEAN]
    /\ \A a \in Addr : log[a] \in Seq([t : 0..MaxTerm, v : SUBSET Ids,
                                       nv : SUBSET Ids, k : Kinds,
                                       cl : SUBSET Ids, g : SUBSET Addr])
    /\ cur \in [Addr -> 0..MaxTerm]
    /\ voted \in [Addr -> Ids \cup {NoId}]
    /\ role \in [Addr -> {"f", "l"}]
    /\ cidx \in [Addr -> 0..MaxIdx]
    /\ start \in [Addr -> 0..MaxIdx]
    /\ match \in [Addr -> [Ids -> 0..MaxIdx]]
    /\ heard \in [Addr -> BOOLEAN]
    /\ view \in [Addr -> SUBSET Ids]
    /\ disc \in [Addr -> [kind : {"none", "boot", "join", "rejoin"},
                          set : SUBSET Ids]]
    /\ op \in [Addr -> [kind : {"none", "join", "promote", "replace", "prune",
                                "remove"},
                        step : Steps, term : 0..MaxTerm, idx : 0..MaxIdx,
                        at : 0..MaxTerm, who : Ids \cup {NoId},
                        old : Ids \cup {NoId}]]
    /\ cut \subseteq Addr
    /\ lost \subseteq Kinds
    /\ faults \in 0..MaxFaults
    /\ bounces \in 0..MaxBounces
    /\ data \in 0..MaxData
    /\ taint \in [Addr -> Taints]
    /\ marks \subseteq Marks

InitVoters == {<<a, 0>> : a \in 1..Target}
BootEntry(S) == Entry(0, [v |-> S, nv |-> {}], "c", S, {})
InitEntry ==
    LET V == {<<a, 0>> : a \in 1..(Target - 1)} IN
    IF StartDegraded
    THEN Entry(0, [v |-> V, nv |-> {<<a, 0>> : a \in (Target..NA) \ Fresh}],
               "c", V, {})
    ELSE BootEntry(InitVoters)

\* clusterfx refuses to start a process with this config.
Starts == ~(EmptySeeds /\ RejectEmptySeeds /\ Expect > 1)
Member0(a) ==
    StartBootstrapped /\ a \notin Fresh /\ (a <= Target \/ StartDegraded)

Init ==
    /\ up = [a \in Addr |-> Starts]
    /\ gen = [a \in Addr |-> 0]
    /\ rid = [a \in Addr |-> <<a, 0>>]
    /\ running = [a \in Addr |-> Member0(a) \/ ~StartLate]
    /\ log = [a \in Addr |-> IF Member0(a) THEN <<InitEntry>> ELSE <<>>]
    /\ cur = [a \in Addr |-> 0]
    /\ voted = [a \in Addr |-> NoId]
    /\ role = [a \in Addr |-> "f"]
    /\ cidx = [a \in Addr |-> 0]
    /\ start = [a \in Addr |-> 0]
    /\ match = [a \in Addr |-> [x \in Ids |-> 0]]
    /\ heard = [a \in Addr |-> FALSE]
    /\ view = [a \in Addr |-> {}]
    /\ disc = [a \in Addr |-> NoDisc]
    /\ op = [a \in Addr |-> NoOp]
    /\ cut = {}
    /\ committed = [i \in Idx |-> IF StartBootstrapped /\ i = 1
                                   THEN InitEntry ELSE NoEntry]
    /\ lost = {}
    /\ everLed = {}
    /\ faults = 0
    /\ bounces = 0
    /\ data = 0
    /\ taint = [a \in Addr |-> "none"]
    /\ marks = {}

----------------------------------------------------------------------------
\* leader contact.

\* two processes with the same cluster ghost are in one cluster.
SameCluster(x, y) == Cl(x) /= {} /\ Cl(x) = Cl(y)

\* the leader l sends AppendEntries to the address p.  hashicorp/raft sends
\* to the address of each server of its latest configuration.
Reaches(l, p) ==
    /\ \E x \in Servers(LCfg(l)) : x[1] = p /\ x /= rid[l]
    /\ l \notin cut
    /\ p \notin cut

\* no process that the leader l reaches has a higher term.  a higher term
\* elsewhere does not end the term of l, because l never learns it.
Undeposed(l) ==
    /\ IsLdr(l)
    /\ \A p \in Addr : up[p] /\ running[p] /\ Reaches(l, p) => cur[p] <= cur[l]

\* the process p has a leader.  it got AppendEntries from the leader of its
\* term, and that leader still sends them.  hashicorp/raft clears the leader
\* after a heartbeat timeout with no AppendEntries.  the model clears it at
\* once.
Heard(p) ==
    /\ heard[p]
    /\ \E l \in Addr : /\ IsLdr(l)
                      /\ cur[l] = cur[p]
                      /\ SameCluster(l, p)
                      /\ (l = p \/ Reaches(l, p))

\* a live leader of the cluster of c sends AppendEntries to c.  c gets them
\* before its election timeout, unless the step uses a disruption.
Contact(c) ==
    \E l \in Addr \ {c} : Undeposed(l) /\ SameCluster(l, c) /\ Reaches(l, c)

\* a live leader of the cluster of c committed its latest configuration, and
\* that configuration does not have the raft ID of c.  before the commit, c
\* is still a voter of the committed configuration and can win an election.
Removed(c) ==
    \E l \in Addr \ {c} :
        /\ Undeposed(l)
        /\ SameCluster(l, c)
        /\ LCI(l) <= cidx[l]
        /\ rid[c] \notin Servers(LCfg(l))

\* the latest configuration of a live leader of the cluster of a has the raft
\* ID of a.
Member(a) ==
    \E l \in Addr \ {a} :
        /\ Undeposed(l)
        /\ SameCluster(l, a)
        /\ rid[a] \in Servers(LCfg(l))

----------------------------------------------------------------------------
\* raft.

UpToDate(c, p) ==
    \/ LastTerm(c) > LastTerm(p)
    \/ LastTerm(c) = LastTerm(p) /\ Len(log[c]) >= Len(log[p])

\* the vote rule of the rpcGate.  "voter" grants only when the own raft ID is
\* a voter of the own latest configuration.  "member" also grants as a
\* nonvoter.  "memberaddr" is "member" when no other raft ID of the
\* configuration has the address of p.  "any" is hashicorp/raft alone.  the
\* rpcGate refuses RequestVote and RequestPreVote with this rule.
VoteAllowed(p) ==
    LET Cp == LCfg(p) IN
    CASE VoteRule = "voter"      -> rid[p] \in Cp.v
      [] VoteRule = "member"     -> rid[p] \in Servers(Cp)
      [] VoteRule = "memberaddr" ->
            /\ rid[p] \in Servers(Cp)
            /\ ~\E s \in Servers(Cp) : s[1] = p /\ s /= rid[p]
      [] OTHER                   -> TRUE

\* the RequestVote check of the rpcGate on p for the candidate c.  "fresh"
\* refuses a candidate whose log is behind the log of p.  "member" refuses a
\* candidate that is not in the latest configuration of p.  a refused
\* request leaves the term of p unchanged.
GateTakes(p, c) ==
    CASE VoteGate = "fresh"  -> UpToDate(c, p)
      [] VoteGate = "member" -> rid[c] \in Servers(LCfg(p))
      [] OTHER               -> TRUE

\* requestVote of hashicorp/raft on the process p for the candidate c.  with
\* CandidateCheck it refuses a candidate that is no voter of its latest
\* configuration.  requestPreVote checks this always, because the rpcGate
\* clears the ID only in RequestVote.  with Sticky, p refuses while it has a
\* leader, and a leader always has itself.
Grants(p, c, T) ==
    LET Cp == LCfg(p) IN
    /\ up[p]
    /\ running[p]
    /\ p \notin cut
    /\ \/ T > cur[p]
       \/ T = cur[p] /\ role[p] /= "l" /\ voted[p] \in {NoId, rid[c]}
    /\ CandidateCheck /\ Servers(Cp) /= {} => rid[c] \in Cp.v
    /\ PreVote /\ Servers(Cp) /= {} => rid[c] \in Cp.v
    /\ Sticky => ~Heard(p)
    /\ VoteAllowed(p)
    /\ GateTakes(p, c)
    /\ UpToDate(c, p)

\* one election at term T.  G is the set of target IDs whose processes grant
\* the vote.  G is the smallest set that gives a majority with the vote of c.
\* c has no leader.  when a live leader still sends to c, c lost the race
\* with its heartbeat, and the election uses a disruption.
ElectAt(c, G, T) ==
    LET C == LCfg(c)
        Gp == {x[1] : x \in G}
        n == Len(log[c])
        dis == Contact(c)
    IN
    /\ up[c]
    /\ running[c]
    /\ c \notin cut
    /\ role[c] /= "l"
    /\ rid[c] \in C.v
    /\ ~Heard(c)
    /\ dis => bounces < MaxBounces
    /\ T <= MaxTerm
    /\ n < MaxIdx
    /\ G \subseteq C.v \ {rid[c]}
    /\ 2 * (Cardinality(G) + 1) > Cardinality(C.v)
    /\ 2 * Cardinality(G) <= Cardinality(C.v)
    /\ \A x \in G : x[1] /= c /\ Grants(x[1], c, T)
    /\ cur' = [p \in Addr |-> IF p = c \/ p \in Gp THEN T ELSE cur[p]]
    /\ voted' = [p \in Addr |-> IF p = c \/ p \in Gp THEN rid[c] ELSE voted[p]]
    /\ role' = [p \in Addr |-> IF p = c THEN "l"
                              ELSE IF p \in Gp THEN "f" ELSE role[p]]
    /\ log' = [log EXCEPT ![c] = Append(@, Entry(T, C, "n", Cl(c), Gone(c)))]
    /\ cidx' = [p \in Addr |-> IF p \in Gp THEN 0 ELSE cidx[p]]
    /\ start' = [p \in Addr |-> IF p = c THEN n + 1
                               ELSE IF p \in Gp THEN 0 ELSE start[p]]
    /\ match' = [p \in Addr |-> IF p = c \/ p \in Gp THEN ZeroMatch
                               ELSE match[p]]
    /\ heard' = [p \in Addr |-> IF p = c THEN TRUE
                               ELSE IF p \in Gp THEN FALSE ELSE heard[p]]
    /\ taint' = [p \in Addr |-> IF p = c \/ p \in Gp THEN "none"
                               ELSE taint[p]]
    /\ marks' = IF Removed(c) THEN marks \cup {"win"} ELSE marks
    /\ bounces' = IF dis THEN bounces + 1 ELSE bounces
    /\ everLed' = everLed \cup {Cl(c)}
    \* the new leader must store every committed entry of its cluster.  the
    \* first entry is a bootstrap configuration, and bootstrapFromPeer can
    \* store another one at index 1.
    /\ lost' = lost \cup
          IF committed[1].cl /= Cl(c) THEN {}
          ELSE {committed[i].k :
                  i \in {j \in 2..MaxIdx : /\ committed[j] /= NoEntry
                                          /\ \/ j > n
                                             \/ log[c][j] /= committed[j]}}
    /\ UNCHANGED <<procVars, discVars, op, cut, committed, faults, data>>

\* a voter with a higher term rejects c, and c adopts that term and runs
\* again.  the second term choice models both elections in one step.
\* without it, c never wins when a voter has a higher term than c.
Elect(c, G) ==
    LET hi == {cur[c]} \cup {cur[x[1]] : x \in G}
        top == CHOOSE m \in hi : \A k \in hi : k <= m
    IN \E T \in {cur[c] + 1, top + 1} : ElectAt(c, G, T)

\* requestVote of hashicorp/raft raises the term of p to T and refuses the
\* vote.  with CandidateCheck it first refuses a candidate that is in no
\* role in its latest configuration, and then the term stays.  a request
\* that the rpcGate refuses also leaves the term.
Bumps(p, c, T) ==
    LET Cp == LCfg(p) IN
    /\ up[p]
    /\ running[p]
    /\ p \notin cut
    /\ c \notin cut
    /\ VoteAllowed(p)
    /\ GateTakes(p, c)
    /\ CandidateCheck /\ Servers(Cp) /= {} => rid[c] \in Servers(Cp)
    /\ Sticky => ~Heard(p)
    /\ T > cur[p]

\* an election that c does not win.  without PreVote, c takes the next term
\* and sends RequestVote to the address of each voter of its latest
\* configuration.  each process that takes the request without a vote also
\* takes the term.  a leader that later sends AppendEntries to such a process
\* steps down.  each failed election uses one disruption.  taint records
\* whether a removed process or a member started the term, for the marks.
Campaign(c) ==
    LET C == LCfg(c)
        T == cur[c] + 1
        R == {p \in Addr \ {c} : (\E x \in C.v : x[1] = p) /\ Bumps(p, c, T)}
        rm == Removed(c)
    IN
    /\ ~PreVote
    /\ up[c]
    /\ running[c]
    /\ role[c] /= "l"
    /\ rid[c] \in C.v
    /\ ~Heard(c)
    /\ T <= MaxTerm
    /\ bounces < MaxBounces
    /\ cur' = [p \in Addr |-> IF p = c \/ p \in R THEN T ELSE cur[p]]
    /\ voted' = [p \in Addr |-> IF p = c THEN rid[c]
                               ELSE IF p \in R THEN NoId ELSE voted[p]]
    /\ role' = [p \in Addr |-> IF p \in R THEN "f" ELSE role[p]]
    /\ cidx' = [p \in Addr |-> IF p \in R /\ role[p] = "l" THEN 0
                              ELSE cidx[p]]
    /\ start' = [p \in Addr |-> IF p \in R /\ role[p] = "l" THEN 0
                               ELSE start[p]]
    /\ match' = [p \in Addr |-> IF p \in R /\ role[p] = "l" THEN ZeroMatch
                               ELSE match[p]]
    /\ heard' = [p \in Addr |-> IF p = c \/ p \in R THEN FALSE ELSE heard[p]]
    /\ taint' = [p \in Addr |->
                   CASE ~rm /\ (p = c \/ p \in R) -> "member"
                     [] p = c                      -> "own"
                     [] p \in R                    -> "vote"
                     [] OTHER                      -> taint[p]]
    \* "hit" is a removed process that raises the term of a leader or of a
    \* process that has a leader.
    /\ marks' = IF rm /\ \E p \in R : (role[p] = "l" \/ Heard(p))
                THEN marks \cup {"hit"} ELSE marks
    /\ bounces' = bounces + 1
    /\ UNCHANGED <<procVars, log, discVars, op, cut, committed, lost, everLed,
                   faults, data>>

\* the last index where the logs of p and l have the same term.
MatchPoint(p, l) ==
    LET J == {j \in 0..Min(Len(log[p]), Len(log[l])) :
                 j = 0 \/ log[p][j].t = log[l][j].t}
    IN CHOOSE j \in J : \A i \in J : i <= j

Merge(p, m, ents) ==
    LET conflict == \E i \in 1..Len(ents) :
                       m + i <= Len(log[p]) /\ log[p][m + i].t /= ents[i].t
    IN IF ~conflict /\ Len(log[p]) >= m + Len(ents)
       THEN log[p]
       ELSE SubSeq(log[p], 1, m) \o ents

\* the servers that the latest configuration change of the leader l removed.
\* l sends AppendEntries to them one more time.
Dropped(l) ==
    LET i == LCI(l) IN
    IF i <= 1 THEN {} ELSE Servers(CfgOf(log[l][i - 1])) \ Servers(LCfg(l))

\* AppendEntries from the leader l to the target ID x with n entries.  the
\* process on the address of x answers with its own state.  a leader that
\* gets a higher term steps down, and marks records who raised that term.
AppendN(l, x, n) ==
    LET p == x[1]
        m == MatchPoint(p, l)
        nl == Merge(p, m, SubSeq(log[l], m + 1, m + n))
    IN
    /\ IsLdr(l)
    /\ x \in (Servers(LCfg(l)) \cup Dropped(l)) \ {rid[l]}
    /\ p /= l
    /\ up[p]
    /\ running[p]
    /\ l \notin cut
    /\ p \notin cut
    /\ IF cur[p] > cur[l]
       THEN /\ cur' = [cur EXCEPT ![l] = cur[p]]
            /\ voted' = [voted EXCEPT ![l] = NoId]
            /\ role' = [role EXCEPT ![l] = "f"]
            /\ cidx' = [cidx EXCEPT ![l] = 0]
            /\ start' = [start EXCEPT ![l] = 0]
            /\ match' = [match EXCEPT ![l] = ZeroMatch]
            /\ heard' = [heard EXCEPT ![l] = FALSE]
            /\ taint' = [taint EXCEPT ![l] = "none"]
            /\ marks' = IF taint[p] = "none" THEN marks
                        ELSE marks \cup {taint[p]}
            /\ UNCHANGED log
       ELSE /\ cur' = [cur EXCEPT ![p] = cur[l]]
            /\ voted' = [voted EXCEPT ![p] =
                            IF cur[l] > cur[p] THEN NoId ELSE @]
            /\ role' = [role EXCEPT ![p] = "f"]
            /\ cidx' = [cidx EXCEPT ![p] = 0]
            /\ start' = [start EXCEPT ![p] = 0]
            /\ log' = [log EXCEPT ![p] = nl]
            /\ match' = [match EXCEPT ![p] = ZeroMatch, ![l][x] = Max(@, m + n)]
            /\ heard' = [heard EXCEPT ![p] = TRUE]
            /\ taint' = [taint EXCEPT ![p] = "none"]
            /\ UNCHANGED marks
    /\ UNCHANGED <<procVars, view, disc, op, cut, committed, lost,
                   everLed, faults, bounces, data>>

\* one entry or all of them.  a batch of one entry lets a process store a
\* configuration entry before the entry after it.
AppendEntries(l, x) ==
    LET rest == Len(log[l]) - MatchPoint(x[1], l) IN
    \E n \in {rest} \cup IF OneEntryBatches THEN {Min(1, rest)} ELSE {} :
        AppendN(l, x, n)

AppendAll(l, x) ==
    AppendN(l, x, Len(log[l]) - MatchPoint(x[1], l))

Acked(l, N) ==
    {v \in LCfg(l).v : v = rid[l] \/ match[l][v] >= N}

\* the leader commits up to N.  a leader that is no voter of its committed
\* latest configuration steps down.
Commit(l) ==
    \E N \in (cidx[l] + 1)..Len(log[l]) :
        /\ IsLdr(l)
        /\ log[l][N].t = cur[l]
        /\ 2 * Cardinality(Acked(l, N)) > Cardinality(LCfg(l).v)
        /\ \A M \in (N + 1)..Len(log[l]) :
              ~(2 * Cardinality(Acked(l, M)) > Cardinality(LCfg(l).v))
        /\ LET mine == committed[1] = NoEntry \/ committed[1].cl = Cl(l)
               out == LCI(l) <= N /\ rid[l] \notin LCfg(l).v
           IN
           /\ committed' = IF ~mine THEN committed
                           ELSE [i \in Idx |->
                                    IF i <= N /\ committed[i] = NoEntry
                                    THEN log[l][i] ELSE committed[i]]
           /\ lost' = lost \cup
                 IF ~mine THEN {}
                 ELSE {committed[i].k :
                         i \in {j \in 2..N : /\ committed[j] /= NoEntry
                                            /\ committed[j] /= log[l][j]}}
           /\ role' = [role EXCEPT ![l] = IF out THEN "f" ELSE @]
           /\ cidx' = [cidx EXCEPT ![l] = IF out THEN 0 ELSE N]
           /\ start' = [start EXCEPT ![l] = IF out THEN 0 ELSE @]
           /\ match' = [match EXCEPT ![l] = IF out THEN ZeroMatch ELSE @]
           /\ heard' = [heard EXCEPT ![l] = IF out THEN FALSE ELSE @]
        /\ UNCHANGED <<procVars, log, cur, voted, discVars, op, cut,
                       everLed, faults, bounces, data, taint, marks>>

StepDown(l) ==
    /\ IsLdr(l)
    /\ bounces < MaxBounces
    /\ role' = [role EXCEPT ![l] = "f"]
    /\ cidx' = [cidx EXCEPT ![l] = 0]
    /\ start' = [start EXCEPT ![l] = 0]
    /\ match' = [match EXCEPT ![l] = ZeroMatch]
    /\ heard' = [heard EXCEPT ![l] = FALSE]
    /\ bounces' = bounces + 1
    /\ UNCHANGED <<procVars, log, cur, voted, discVars, op, cut,
                   committed, lost, everLed, faults, data, taint, marks>>

WriteData(l) ==
    /\ IsLdr(l)
    /\ data < MaxData
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] =
                  Append(@, Entry(cur[l], LCfg(l), "d", Cl(l), Gone(l)))]
    /\ data' = data + 1
    /\ UNCHANGED <<procVars, cur, voted, role, cidx, start, match, heard,
                   discVars, op, cut, committed, lost, everLed, faults,
                   bounces, taint, marks>>

\* the process a loses all raft traffic, and later gets it back.  each cut
\* uses one disruption.  probes and join requests still pass, as ProbeFails
\* allows.  the replace loop still sees a as live, so the cut is shorter
\* than the dead time floor.
Cut(a) ==
    /\ Partitions
    /\ up[a]
    /\ cut = {}
    /\ bounces < MaxBounces
    /\ cut' = {a}
    /\ bounces' = bounces + 1
    /\ UNCHANGED <<procVars, raftVars, discVars, op, committed, lost, everLed,
                   faults, data, taint, marks>>

Heal(a) ==
    /\ a \in cut
    /\ cut' = cut \ {a}
    /\ UNCHANGED <<procVars, raftVars, discVars, op, ghostVars>>

----------------------------------------------------------------------------
\* processes.

\* the latest committed configuration of the cluster that committed first.
CommittedCfg ==
    LET I == {i \in Idx : committed[i].k = "c"} IN
    IF I = {} THEN NoCfg
    ELSE CfgOf(committed[CHOOSE i \in I : \A j \in I : j <= i])

\* with MinorityFaults only a voter of the committed configuration dies, and
\* its death leaves a live majority of those voters.  a cluster that loses
\* its majority stops, and the vote rule cannot change that.
Die(a) ==
    /\ up[a]
    /\ faults < MaxFaults
    /\ MinorityFaults =>
          LET V == CommittedCfg.v IN
          /\ rid[a] \in V
          /\ 2 * Cardinality({v \in V : v /= rid[a] /\ Live(v)})
               > Cardinality(V)
    /\ up' = [up EXCEPT ![a] = FALSE]
    /\ role' = [role EXCEPT ![a] = "f"]
    /\ cidx' = [cidx EXCEPT ![a] = 0]
    /\ start' = [start EXCEPT ![a] = 0]
    /\ match' = [match EXCEPT ![a] = ZeroMatch]
    /\ heard' = [heard EXCEPT ![a] = FALSE]
    /\ faults' = faults + 1
    /\ op' = [op EXCEPT ![a] = NoOp]
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ UNCHANGED <<gen, rid, running, log, cur, voted, view, cut,
                   committed, lost, everLed, bounces, data, taint, marks>>

\* the process comes back with its raft store.  a store with a term or a
\* log is existing state, and the process answers raft calls at once.
RestartDisk(a) ==
    /\ Starts
    /\ ~InMemory
    /\ ~up[a]
    /\ up' = [up EXCEPT ![a] = TRUE]
    /\ running' = [running EXCEPT ![a] =
                      log[a] /= <<>> \/ cur[a] > 0 \/ ~StartLate]
    /\ UNCHANGED <<gen, rid, raftVars, view, disc, op, cut, ghostVars>>

\* the process comes back with an empty raft store.  New writes a new store
\* generation, and the raft ID is the node ID with it.  ReuseId TRUE keeps
\* the raft ID, as the code did without a generation.
RestartEmpty(a) ==
    /\ Starts
    /\ EmptyDisk
    /\ ~up[a]
    /\ gen[a] < MaxGen
    /\ up' = [up EXCEPT ![a] = TRUE]
    /\ gen' = [gen EXCEPT ![a] = @ + 1]
    /\ rid' = [rid EXCEPT ![a] = IF ReuseId THEN @ ELSE <<a, gen[a] + 1>>]
    /\ running' = [running EXCEPT ![a] = ~StartLate]
    /\ log' = [log EXCEPT ![a] = <<>>]
    /\ cur' = [cur EXCEPT ![a] = 0]
    /\ voted' = [voted EXCEPT ![a] = NoId]
    /\ view' = [view EXCEPT ![a] = {}]
    /\ taint' = [taint EXCEPT ![a] = "none"]
    /\ UNCHANGED <<role, cidx, start, match, heard, disc, op, cut, committed,
                   lost, everLed, faults, bounces, data, marks>>

Restart(a) == RestartDisk(a) \/ RestartEmpty(a)

Boot(a, S) ==
    /\ log' = [log EXCEPT ![a] = <<BootEntry(S)>>]
    /\ running' = [running EXCEPT ![a] = TRUE]

\* clusterfx with BootstrapExpect > 1 and no Join and no Peers gives raftcoord
\* a voter list of the process alone.  raftcoord.New bootstraps it.
SoloBoot(a) ==
    /\ EmptySeeds
    /\ up[a]
    /\ log[a] = <<>>
    /\ Boot(a, {rid[a]})
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, heard,
                   discVars, op, cut, ghostVars>>

\* discoverOnce with b, a peer in a cluster.  bootstrapFromPeer copies the
\* latest configuration of b when it has the raft ID of a as a voter.  when it
\* has a as a nonvoter, a starts to answer raft calls.  otherwise a sends a
\* join request.
PeerStep(a, b) ==
    LET C == LCfg(b) IN
    /\ view' = [view EXCEPT ![a] = {}]
    /\ IF PeerBoot /\ rid[a] \in C.v /\ log[a] = <<>>
       THEN /\ log' = [log EXCEPT ![a] = <<Entry(0, C, "c", Cl(b), {})>>]
            /\ running' = [running EXCEPT ![a] = TRUE]
            /\ disc' = [disc EXCEPT ![a] = NoDisc]
       ELSE /\ running' = [running EXCEPT ![a] =
                              IF PeerBoot /\ rid[a] \in C.nv THEN TRUE ELSE @]
            /\ disc' = [disc EXCEPT ![a] = [kind |-> "join", set |-> {}]]
            /\ UNCHANGED log

\* one discoverOnce round.  R is the set of peers whose probe gets ok.
\* discoverLoop runs while the own latest configuration of the process does
\* not have its raft ID and its own table has no Removed row for it.  a
\* join-only process never bootstraps.
Probe(a, R) ==
    LET seen  == {b \in R : InCluster(b)}
        fr    == {rid[b] : b \in R \ seen} \cup {rid[a]}
        first == FirstN(fr, Expect)
        agree == \A id \in first \ {rid[a]} :
                    /\ Cardinality(view[id[1]]) >= Expect
                    /\ FirstN(view[id[1]], Expect) = first
        failed == R /= Addr \ {a}
    IN
    /\ ~EmptySeeds
    /\ up[a]
    /\ ~InCluster(a)
    /\ ~TableRemoved(a)
    /\ disc[a].kind = "none"
    /\ R \subseteq UpOthers(a)
    /\ IF seen /= {}
       THEN \E b \in seen : PeerStep(a, b)
       ELSE IF failed /\ ~DropTimedOutProbes
       THEN /\ view' = [view EXCEPT ![a] = {}]
            /\ UNCHANGED <<disc, running, log>>
       ELSE /\ Expect > 0
            /\ a \notin JoinOnly
            /\ view' = [view EXCEPT ![a] = fr]
            /\ disc' = [disc EXCEPT ![a] =
                   IF /\ Cardinality(fr) >= Expect
                      /\ rid[a] \in first
                      /\ agree
                   THEN [kind |-> "boot", set |-> first]
                   ELSE NoDisc]
            /\ UNCHANGED <<running, log>>
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, heard,
                   op, cut, committed, lost, everLed, faults, bounces, data,
                   taint, marks>>

ProbeAny(a) ==
    \E R \in IF ProbeFails THEN SUBSET UpOthers(a) ELSE {UpOthers(a)} :
        Probe(a, R)
ProbeGood(a) == Probe(a, UpOthers(a))

\* rejoinIfRemoved.  a process that is in its own latest configuration, has
\* no leader and has no Removed row in its own table probes the seeds.  it
\* asks to join when the latest
\* configuration of a peer in a cluster does not have its raft ID.  the
\* leader removes a nonvoter that is down, and the nonvoter never gets that
\* entry.  "rejoin" marks a request from a process that a live leader has.
ReProbe(a, R) ==
    LET seen == {b \in R : InCluster(b)} IN
    /\ Rejoin
    /\ ~EmptySeeds
    /\ up[a]
    /\ InCluster(a)
    /\ ~Heard(a)
    /\ ~TableRemoved(a)
    /\ disc[a].kind = "none"
    /\ R \subseteq UpOthers(a)
    /\ \E b \in seen : RejoinAlways \/ rid[a] \notin Servers(LCfg(b))
    /\ disc' = [disc EXCEPT ![a] = [kind |-> "rejoin", set |-> {}]]
    /\ marks' = IF Member(a) THEN marks \cup {"rejoin"} ELSE marks
    /\ UNCHANGED <<procVars, raftVars, view, op, cut, committed, lost,
                   everLed, faults, bounces, data, taint>>

ReProbeAny(a) ==
    \E R \in IF ProbeFails THEN SUBSET UpOthers(a) ELSE {UpOthers(a)} :
        ReProbe(a, R)
ReProbeGood(a) == ReProbe(a, UpOthers(a))

\* BootstrapCluster.  it fails on a process with a raft store.
ActBoot(a) ==
    /\ up[a]
    /\ disc[a].kind = "boot"
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ IF log[a] /= <<>>
       THEN UNCHANGED <<log, running>>
       ELSE Boot(a, disc[a].set)
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, heard,
                   view, op, cut, ghostVars>>

\* the join request reaches the leader L.  HandleJoin waits for voterOpSem
\* and a barrier, then addJoiningMember reads the configuration.  this is the
\* read step of the join.  every join pins a configuration index first.
\* with StartLate an accepted joiner starts to answer raft calls.  a join of
\* discoverLoop stops when the process is in a cluster.  the leader refuses
\* a node whose row in its own table is Removed.
ActJoin(a) ==
    /\ up[a]
    /\ disc[a].kind \in {"join", "rejoin"}
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ IF \/ ~\E L \in Addr : IsLdr(L)
          \/ disc[a].kind = "join" /\ InCluster(a)
       THEN UNCHANGED <<running, op>>
       ELSE \E L \in Addr :
              LET n == rid[a]
                  C == LCfg(L)
                  ev == {s \in Servers(C) : s[1] = a /\ s /= n}
                  old == IF ev = {} THEN NoId ELSE CHOOSE s \in ev : TRUE
              IN
              /\ IsLdr(L)
              /\ op[L].kind = "none"
              /\ Stable(L)
              /\ CASE RemovedRow /\ a \in Gone(L) ->
                        UNCHANGED <<running, op>>
                   [] n \in C.v ->
                        UNCHANGED <<running, op>>
                   [] n \in C.nv ->
                        /\ running' = [running EXCEPT ![a] = TRUE]
                        /\ UNCHANGED op
                   [] (\E s \in ev : s \in C.v) /\ Cardinality(C.v) <= 2 ->
                        UNCHANGED <<running, op>>
                   [] OTHER ->
                        /\ op' = [op EXCEPT ![L] =
                               [kind |-> "join", step |-> "jpin",
                                term |-> cur[L], idx |-> 0, at |-> 0,
                                who |-> n, old |-> old]]
                        /\ UNCHANGED running
    /\ UNCHANGED <<up, gen, rid, log, cur, voted, role, cidx, start, match,
                   heard, view, cut, ghostVars>>

\* the replace loop prunes a nonvoter whose process is down or whose address
\* has a process with another raft ID.
PruneDead(id) == ~up[id[1]] \/ rid[id[1]] /= id

NewOp(a, kind, step, who, old) ==
    op' = [op EXCEPT ![a] =
              [kind |-> kind, step |-> step, term |-> cur[a], idx |-> 0,
               at |-> 0, who |-> who, old |-> old]]

\* the replace loop on the leader.  this is the read step of a prune, of a
\* promotion or of a replacement.  the loop promotes while the voter count
\* is below the target, and replaces a dead voter at the target or more.
LoopStep(a) ==
    LET C == LCfg(a)
        me == rid[a]
    IN
    /\ ReplaceLoop
    /\ IsLdr(a)
    /\ op[a].kind = "none"
    /\ Cardinality(C.v) >= 2
    /\ \/ \E nv \in C.nv \ {me} :
             /\ PruneDead(nv)
             /\ NewOp(a, "prune", "xpin", nv, NoId)
       \/ /\ Cardinality(C.v) < LTarget(a)
          /\ \E cand \in C.nv \ {me} :
                /\ Live(cand)
                /\ NewOp(a, "promote", "ppin", cand, NoId)
       \/ /\ Cardinality(C.v) >= LTarget(a)
          /\ \E dead \in C.v \ {me}, cand \in C.nv :
                /\ ~Live(dead)
                /\ cand /= dead
                /\ Live(cand)
                /\ NewOp(a, "replace", "rpin", cand, dead)
    /\ UNCHANGED <<procVars, raftVars, discVars, cut, ghostVars>>

\* the operator proposes CmdRemoveNode for the node on the address a.  the
\* entry sets the Removed row of a in the table.  hashicorp/raft takes it on
\* any leader.
TablePut(l, a) ==
    /\ IsLdr(l)
    /\ a \notin Gone(l)
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] =
                  Append(@, Entry(cur[l], LCfg(l), "t", Cl(l),
                                  Gone(l) \cup {a}))]
    /\ UNCHANGED <<procVars, cur, voted, role, cidx, start, match, heard,
                   discVars, op, cut, ghostVars>>

\* after its CmdRemoveNode commits, the operator calls RemoveServer for the
\* raft ID on the address a.  RemoveServer waits for voterOpSem.  this is
\* the read step of the call.
OperatorRemove(l, a) ==
    LET C == LCfg(l) IN
    /\ IsLdr(l)
    /\ op[l].kind = "none"
    /\ cidx[l] > 0
    /\ a \in log[l][cidx[l]].g
    /\ \E x \in Servers(C) :
          /\ x[1] = a
          /\ x /= rid[l]
          /\ Cardinality(C.v \ {x}) >= 2
          /\ NewOp(l, "remove", "trm", x, NoId)
    /\ UNCHANGED <<procVars, raftVars, discVars, cut, ghostVars>>

----------------------------------------------------------------------------
\* membership operation steps.

Abort(a) ==
    /\ op' = [op EXCEPT ![a] = NoOp]
    /\ UNCHANGED <<running, log, committed>>

\* hashicorp/raft takes the change on its leader loop.  a follower answers
\* ErrNotLeader.  a leader waits until its latest configuration and its
\* no-op entry are committed.  a nonzero prev must equal the index of the
\* latest configuration.  the call sets op.idx to the index of its own entry.
RaftCall(a, kind, id, prev, next) ==
    LET p == IF PrevIndexZero THEN 0 ELSE prev
        nc == NextCfg(LCfg(a), kind, id)
    IN
    /\ ~IsLdr(a) \/ Stable(a)
    /\ IF \/ ~IsLdr(a)
          \/ p /= 0 /\ LCI(a) /= p
          \/ nc.v = {}
          \/ DupAddr(nc)
       THEN Abort(a)
       ELSE /\ Len(log[a]) < MaxIdx
            /\ log' = [log EXCEPT ![a] =
                          Append(@, Entry(cur[a], nc, "c", Cl(a), Gone(a)))]
            /\ op' = [op EXCEPT ![a].step = next, ![a].idx = Len(log[a]) + 1,
                                ![a].at = cur[a]]
            /\ UNCHANGED <<running, committed>>

\* pinConfigIndexLocked.  an AddVoter of the leader itself with prevIndex 0
\* gives a configuration index.  a leader that is no voter gets an error.
Pin(a, next) ==
    IF rid[a] \notin LCfg(a).v
    THEN Abort(a)
    ELSE RaftCall(a, "addv", rid[a], 0, next)

\* waitIndexFuture.  the future fails when the leader lost its term after the
\* call.  ok is the check that the code runs after the future returns.
WaitCommit(a, ok, next) ==
    IF ~IsLdr(a) \/ cur[a] /= op[a].at
    THEN Abort(a)
    ELSE /\ cidx[a] >= op[a].idx
         /\ IF ~ok \/ next = "none"
            THEN Abort(a)
            ELSE /\ op' = [op EXCEPT ![a].step = next]
                 /\ UNCHANGED <<running, log, committed>>

\* the join answer.  with StartLate the joiner starts raft.
JoinDone(a) ==
    LET w == op[a].who IN
    IF ~IsLdr(a) \/ cur[a] /= op[a].at
    THEN Abort(a)
    ELSE /\ cidx[a] >= op[a].idx
         /\ op' = [op EXCEPT ![a] = NoOp]
         /\ running' = [running EXCEPT ![w[1]] =
                          IF up[w[1]] /\ rid[w[1]] = w THEN TRUE ELSE @]
         /\ UNCHANGED <<log, committed>>

\* a later step of the same operation.  it does not call raft.
Go(a, ok, next) ==
    IF ok
    THEN /\ op' = [op EXCEPT ![a].step = next]
         /\ UNCHANGED <<running, log, committed>>
    ELSE Abort(a)

\* waitLearnerCaughtUp.  while the learner is live, the step waits for its
\* match index.  a timeout while the learner is live is OpTimeout.
Catch(a, pre, caught, next) ==
    IF pre /\ caught THEN Go(a, TRUE, next)
    ELSE IF pre /\ Live(op[a].who) THEN FALSE
    ELSE Abort(a)

OpStep(a) ==
    LET o == op[a]
        pin == IsLdr(a) /\ cur[a] = o.term
        C == LCfg(a)
        caught == Live(o.who) /\ match[a][o.who] >= o.idx
        others == {s \in Servers(C) : s[1] = o.who[1] /\ s /= o.who}
    IN
    /\ up[a]
    /\ o.kind /= "none"
    /\ CASE \* addJoiningMember.  the eviction passes the pinned index, and
            \* the add passes the index of the eviction or the pinned index.
            o.step = "jpin"   -> Pin(a, "jpinw")
         [] o.step = "jpinw"  -> WaitCommit(a, pin, "jchk")
         [] o.step = "jchk"   ->
                IF o.who \in C.nv
                THEN JoinDone(a)
                ELSE IF o.old = NoId \/ o.old \notin Servers(C)
                THEN Go(a, /\ pin
                           /\ o.who \notin C.v
                           /\ o.old = NoId => others = {},
                        "jadd")
                ELSE Go(a, /\ pin
                           /\ o.who \notin C.v
                           /\ o.old \in C.v => Cardinality(C.v) > 2,
                        "jrm")
         [] o.step = "jrm"    -> RaftCall(a, "rm", o.old, o.idx, "jrmw")
         [] o.step = "jrmw"   -> WaitCommit(a, pin, "jadd")
         [] o.step = "jadd"   -> RaftCall(a, "addnv", o.who, o.idx, "jaddw")
         [] o.step = "jaddw"  -> JoinDone(a)
         \* promoteCaughtUpNonvoter.  the AddVoter passes the pinned index.
         [] o.step = "ppin"   -> Pin(a, "ppinw")
         [] o.step = "ppinw"  -> WaitCommit(a, pin, "pchk")
         [] o.step = "pchk"   ->
                Catch(a, /\ pin
                         /\ Cardinality(C.v) < LTarget(a)
                         /\ o.who \in C.nv,
                      caught, "padd")
         [] o.step = "padd"   -> RaftCall(a, "addv", o.who, o.idx, "pw")
         [] o.step = "pw"     -> WaitCommit(a, TRUE, "none")
         \* ReplaceVoter.  the AddNonvoter passes the pinned index, the
         \* RemoveServer the index of the add, and the AddVoter the index of
         \* the removal.
         [] o.step = "rpin"   -> Pin(a, "rpinw")
         [] o.step = "rpinw"  -> WaitCommit(a, pin, "rchk")
         [] o.step = "rchk"   ->
                Go(a, /\ pin
                      /\ o.old \in C.v
                      /\ o.who \notin C.v
                      /\ Cardinality(C.v) > 2,
                   "radd")
         [] o.step = "radd"   -> RaftCall(a, "addnv", o.who, o.idx, "raddw")
         [] o.step = "raddw"  -> WaitCommit(a, TRUE, "rcatch")
         [] o.step = "rcatch" ->
                Catch(a, pin /\ o.who \in C.nv, caught, "rrm")
         [] o.step = "rrm"    -> RaftCall(a, "rm", o.old, o.idx, "rrmw")
         [] o.step = "rrmw"   -> WaitCommit(a, pin, "rpro")
         [] o.step = "rpro"   -> RaftCall(a, "addv", o.who, o.idx, "rprow")
         [] o.step = "rprow"  -> WaitCommit(a, TRUE, "none")
         \* pruneRemovedNonvoters.  the RemoveServer passes the pinned index.
         [] o.step = "xpin"   -> Pin(a, "xpinw")
         [] o.step = "xpinw"  -> WaitCommit(a, pin, "xchk")
         [] o.step = "xchk"   ->
                Go(a, pin /\ o.who \in C.nv /\ PruneDead(o.who), "xrm")
         [] o.step = "xrm"    -> RaftCall(a, "rm", o.who, o.idx, "xrmw")
         [] o.step = "xrmw"   -> WaitCommit(a, TRUE, "none")
         \* RemoveServer of the operator.  it passes prevIndex 0.
         [] o.step = "trm"    -> RaftCall(a, "rm", o.who, 0, "trmw")
         [] o.step = "trmw"   -> WaitCommit(a, TRUE, "none")
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, heard,
                   discVars, cut, lost, everLed, faults, bounces, data, taint,
                   marks>>

\* waitLearnerCaughtUp times out while the learner is live, and the
\* operation stops.  each timeout uses one of the MaxBounces disruptions.
OpTimeout(a) ==
    /\ up[a]
    /\ op[a].step \in {"pchk", "rcatch"}
    /\ bounces < MaxBounces
    /\ bounces' = bounces + 1
    /\ Abort(a)
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, heard,
                   discVars, cut, lost, everLed, faults, data, taint, marks>>

----------------------------------------------------------------------------

Next ==
    \/ \E c \in Addr : \E G \in SUBSET (LCfg(c).v \ {rid[c]}) : Elect(c, G)
    \/ \E l \in Addr : \E x \in Servers(LCfg(l)) \cup Dropped(l) :
          AppendEntries(l, x)
    \/ \E l \in Addr : Commit(l) \/ StepDown(l) \/ WriteData(l)
    \/ \E a \in Addr :
          \/ Campaign(a)
          \/ Cut(a)
          \/ Heal(a)
          \/ Die(a)
          \/ Restart(a)
          \/ SoloBoot(a)
          \/ ProbeAny(a)
          \/ ReProbeAny(a)
          \/ ActBoot(a)
          \/ ActJoin(a)
          \/ LoopStep(a)
          \/ OpStep(a)
          \/ OpTimeout(a)
    \/ \E l \in Addr, a \in RemoveNodes :
          TablePut(l, a) \/ OperatorRemove(l, a)

\* hashicorp/raft sends a removed server its removal one time, and that call
\* can fail.  so a server in Dropped(l) gets no fairness, and a process that
\* was down at that time can miss its removal for ever.
Fairness ==
    /\ WF_vars(\E c \in Addr :
                \E G \in SUBSET (LCfg(c).v \ {rid[c]}) : Elect(c, G))
    /\ \A l \in Addr :
          /\ WF_vars(Commit(l))
          /\ \A x \in Ids :
                WF_vars(x \in Servers(LCfg(l)) /\ AppendAll(l, x))
    /\ \A a \in Addr :
          /\ WF_vars(Restart(a))
          /\ WF_vars(Heal(a))
          /\ WF_vars(ProbeGood(a))
          /\ WF_vars(ReProbeGood(a))
          /\ WF_vars(ActBoot(a))
          /\ SF_vars(ActJoin(a))
          /\ SF_vars(LoopStep(a))
          /\ WF_vars(OpStep(a))

Spec == Init /\ [][Next]_vars /\ Fairness

----------------------------------------------------------------------------
\* properties.

\* two clusters with a leader are two shard tables.
SingleCluster == Cardinality(everLed) <= 1

\* the code never evicts a voter at 2 voters and promotes only below Target.
VotersInRange ==
    \A i \in Idx : committed[i].k = "c" =>
        Cardinality(committed[i].v) \in Min(2, Target)..Target

\* a new leader stores every committed entry of its cluster, and no leader
\* commits another entry at the index of a committed entry.
NoCommittedConfigLost == "c" \notin lost
NoCommittedDataLost == "d" \notin lost

\* a removed process never raises the term of a live leader or of a process
\* that has that leader, and never wins an election while that leader is
\* live.  the leader keeps its term.
RemovedCannotDepose == marks \cap {"hit", "win"} = {}

\* the term that a removed process took in its own failed elections never
\* ends the term of a leader.  the leader adds it back with that term.
NoRejoinDepose == "own" \notin marks

\* the term that a removed process gave to a process without a leader never
\* ends the term of a leader.
NoVoteDepose == "vote" \notin marks

\* the failed elections of a member never end the term of a leader.
NoMemberDepose == "member" \notin marks

\* a process whose raft ID a live leader has never asks to join again.
NoMemberRejoin == "rejoin" \notin marks

\* a live process with a raft store whose configuration does not have its
\* raft ID joins again.  only its death or a Removed row in its own table
\* stops it.
RemovedRejoins ==
    \A a \in Addr :
        (up[a] /\ LCI(a) > 0 /\ ~InCluster(a) /\ ~TableRemoved(a))
            ~> (InCluster(a) \/ ~up[a] \/ TableRemoved(a))

\* the addresses that the entry e leaves with a Removed row and in no role.
Banned(e) == {a \in e.g : ~\E s \in Servers(CfgOf(e)) : s[1] = a}

\* after an entry commits with the Removed row of a node and without the
\* node, the node never gets into a committed configuration again.
NoRemovedRejoin ==
    \A i, j \in Idx :
        (i < j /\ committed[i] /= NoEntry /\ committed[j] /= NoEntry)
            => \A a \in Banned(committed[i]) :
                  ~\E s \in Servers(CfgOf(committed[j])) : s[1] = a

\* the logs are equal after index 1.  bootstrapFromPeer can store another
\* configuration with the same term at index 1, and raft never replaces it.
SameLog(x, y) ==
    /\ Len(log[x]) = Len(log[y])
    /\ \A i \in 2..Len(log[x]) : log[x][i] = log[y][i]

\* a leader has Target voters, every voter runs with the log of the leader,
\* and the configuration is committed.
Converged ==
    \E l \in Addr :
        /\ IsLdr(l)
        /\ Cardinality(LCfg(l).v) = Target
        /\ LCI(l) <= cidx[l]
        /\ \A v \in LCfg(l).v : Live(v) /\ SameLog(v[1], l)

Liveness == <>[]Converged

\* after some point the cluster has a live leader for ever, or a log reaches
\* MaxIdx and the bound stops the check.
StableLeader ==
    \/ <>[](\E l \in Addr : Undeposed(l))
    \/ <>(\E a \in Addr : Len(log[a]) = MaxIdx)

DeadVoter(id) == \E l \in Addr : IsLdr(l) /\ id \in LCfg(l).v /\ ~Live(id)
LiveSpare == \E l \in Addr : IsLdr(l) /\ \E s \in LCfg(l).nv : Live(s)

NoDeadVoterForever ==
    \A id \in Ids :
        (DeadVoter(id) /\ LiveSpare) ~>
            (\/ Live(id)
             \/ \E l \in Addr : /\ IsLdr(l)
                              /\ id \notin LCfg(l).v
                              /\ LCI(l) <= cidx[l])

=============================================================================
