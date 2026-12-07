---------------------------- MODULE RaftMembership ----------------------------
(*
 * the Raft membership layer of the shard table.  the code is discover.go,
 * raftcoord.go and voter_autoreplace.go in pkg/statestore/cluster/raftcoord,
 * on top of hashicorp/raft v1.7.3.
 *
 * processes.  each address runs at most one process.  a process has a raft
 * ID, a raft store and a running raft instance.  a process that dies comes
 * back with its raft store, or with an empty raft store.  with an empty
 * store it keeps its raft ID when ReuseId is TRUE, as the default node ID
 * (the hostname) does.  otherwise it gets a new raft ID.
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
 * configuration, as requestVote of v1.7.3 does.  AppendEntries also
 * goes to the address, and the leader counts the answer under the target
 * ID.  a commit needs the matches of a majority of the voters of the latest
 * configuration of the leader.  a leader takes a configuration change only
 * when its latest configuration and its no-op entry are committed.
 * checkConfiguration refuses two servers on one address.  AddVoter,
 * AddNonvoter and RemoveServer take a prevIndex, and 0 means no check.  a
 * caller waits for the commit of its entry and gets an error when the
 * leader loses its term first.
 *
 * raftcoord.
 *   - raft.NewRaft runs before discovery.  in discovery mode a new disk
 *     store gets a store generation, and the raft ID is the node ID with
 *     the generation.  ReuseId FALSE models it.  static Peers and an
 *     in-memory store keep the node ID as the raft ID.
 *   - rpcGate.  with StartLate a process with an empty store in discovery
 *     mode refuses all raft calls until it bootstraps, a leader accepts its
 *     join, or a peer shows it in a configuration.  VoteRule "voter" is
 *     the code.  a process refuses a vote unless its own ID is a voter of
 *     its latest configuration.
 *   - discoverLoop runs while the own latest configuration of the process
 *     does not have its raft ID.  discoverOnce probes every other
 *     address.  a probe gets ok from a live process, refused from an empty
 *     address, or a timeout from either.  a reply carries the ID,
 *     InCluster, the latest configuration and the fresh list of the peer.
 *     for a peer in a cluster, bootstrapFromPeer bootstraps the
 *     configuration of the peer when it has the raft ID of the process as a
 *     voter and the store is empty.  otherwise the process asks to join.  a
 *     probe that does not get ok stops the bootstrap and clears the fresh
 *     list.  otherwise the first BootstrapExpect fresh IDs bootstrap when
 *     every one of them reports the same first BootstrapExpect.
 *   - with StaticPeers a process with an empty store bootstraps the static
 *     Peers again.
 *   - clusterfx refuses BootstrapExpect > 1 with no Join and no Peers.
 *   - pinConfigIndexLocked commits an AddVoter of the leader itself with
 *     prevIndex 0 and reads the configuration again.  every membership
 *     operation starts with it, and each later raft call passes the index
 *     of the previous entry of the operation.
 *   - addJoiningMember removes an old ID on the Raft address of the joiner
 *     and adds the joiner as a nonvoter.  it refuses a joiner that is a
 *     voter, and it refuses to remove a voter when there are 2 voters.
 *   - the replace loop prunes a dead nonvoter, promotes a live nonvoter
 *     while the voter count is below Target, and replaces a dead voter with
 *     a live nonvoter at Target voters or more.  Target is BootstrapExpect,
 *     else the voter count of Peers, else 3.  ReplaceVoter adds the
 *     nonvoter, waits for its catch up, removes the dead voter and promotes
 *     the nonvoter.
 *   - voterOpSem lets one membership operation run on each process.
 *   - every decision is a read step.  every raft call is a separate apply
 *     step, so a leader can lose and win its role between the two.
 *
 * abstractions.  the routing table, leases, heartbeats, AZs, timers and
 * PreVote are not modelled.  the replace loop can act at any time after a
 * death.  this includes every time that the dead time floor and LastSeenMS
 * allow.  the model knows which processes are live, so a live member that
 * the code takes as dead is not modelled.  an election and an AppendEntries
 * call are one step each.  AppendEntries starts at the last index where the
 * two logs agree.  waitLearnerCaughtUp waits while the learner is live.  a
 * timeout and a leader step down each use one of the MaxBounces
 * disruptions.  operator calls are not modelled.
 *
 * KNOWN LIMITATION: a cluster with 2 voters that promotes a third stops
 * when the leader dies after the commit and one of the other two lacks the
 * entry.  the process with the entry asks the other for its vote, and
 * requestVote refuses a candidate that is no voter.  the process without
 * the entry is refused by the "voter" rule.  the old leader comes back
 * with a new raft ID, so nothing changes.
 * RaftMembership_OpenPromoteCrash.cfg shows it.
 *
 * KNOWN LIMITATION: the replace loop prunes a dead nonvoter.  when it comes
 * back with its raft store, its own configuration still has its raft ID,
 * so discoverLoop does not run and it never asks to join.
 * RaftMembership_OpenPrunedNonvoterRestart.cfg shows it.
 *
 * KNOWN LIMITATION: static Peers and an in-memory store in discovery mode
 * keep the raft ID when the store is empty.  such a process becomes a voter
 * in its own configuration again and votes without the log that it
 * acknowledged.  RaftMembership_OpenStaticPeersAmnesia.cfg and
 * RaftMembership_OpenInMemoryJoinAmnesia.cfg show it.
 *
 * configs.
 *   - RaftMembership.cfg, RaftMembership_Liveness.cfg,
 *     RaftMembership_AddressReuse*.cfg and RaftMembership_FiveVoters.cfg
 *     check the code in discovery mode with a disk store.
 *   - RaftMembership_Discovery*.cfg check a bootstrap of fresh processes.
 *   - each RaftMembership_Bug*.cfg removes one guard of the code, and
 *     everystate must find a counterexample.
 *   - RaftMembership_Open*.cfg show the known limitation and fail.
 *   - RaftMembership_Design*.cfg check designs for the address reuse loss
 *     without bootstrapFromPeer.  F1 refuses a vote unless the voter is in
 *     its own latest configuration.  F2 gives a new raft ID to an empty
 *     store.  F3 starts raft only after the join.  F1F2Join is F1 and F2,
 *     and refuses all raft calls until the join is accepted.
 *
 * run.
 *   everystate -workers 14 -config RaftMembership.cfg RaftMembership.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
    NA,                 \* addresses 1..NA
    MaxGen,             \* the last store generation of a process
    Target,             \* the voter count that the replace loop restores
    Expect,             \* BootstrapExpect
    MaxFaults,          \* process deaths in one behaviour
    MaxBounces,         \* leader step downs and catch up timeouts
    MaxTerm,            \* the largest raft term that is explored
    MaxIdx,             \* the longest log that is explored
    MaxData,            \* data entries that a leader writes, 0 or 1
    OneEntryBatches,    \* AppendEntries can carry one entry of a longer suffix
    StartBootstrapped,  \* addresses 1..Target start as one bootstrapped cluster
    StartDegraded,      \* that cluster has Target - 1 voters and the rest of
                        \* the addresses as nonvoters
    EmptyDisk,          \* a process can come back with an empty raft store
    ReuseId,            \* a process with an empty store keeps its raft ID
    VoteRule,           \* when a process grants a vote, see Grants
    StartLate,          \* raft starts after the bootstrap or join decision
    EmptySeeds,         \* each process has no Join and no Peers
    RejectEmptySeeds,   \* clusterfx refuses BootstrapExpect > 1 with no seeds
    DropTimedOutProbes, \* a timed out probe counts as an absent peer
    PrevIndexZero,      \* every raft call passes prevIndex 0
    ReplaceLoop,        \* the leader runs the replace loop
    PeerBoot,           \* discovery runs bootstrapFromPeer
    StaticPeers,        \* an empty store bootstraps the static Peers again
    ProbeFails,         \* a probe can get no ok from a live process
    MinorityFaults,     \* only a voter dies, and a live majority stays
    CandidateCheck      \* requestVote refuses a candidate that is no voter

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
    /\ EmptyDisk \in BOOLEAN
    /\ ReuseId \in BOOLEAN
    /\ VoteRule \in {"any", "voter", "member", "memberaddr"}
    /\ StartLate \in BOOLEAN
    /\ EmptySeeds \in BOOLEAN
    /\ RejectEmptySeeds \in BOOLEAN
    /\ DropTimedOutProbes \in BOOLEAN
    /\ PrevIndexZero \in BOOLEAN
    /\ ReplaceLoop \in BOOLEAN
    /\ PeerBoot \in BOOLEAN
    /\ StaticPeers \in BOOLEAN
    /\ ProbeFails \in BOOLEAN
    /\ MinorityFaults \in BOOLEAN
    /\ CandidateCheck \in BOOLEAN
    /\ StaticPeers => ReuseId /\ ~StartLate /\ Expect = 0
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
    view,      \* the fresh list that the process reports to probes
    disc,      \* the decision of the last probe that waits for its second step
    op,        \* the membership operation that the process runs
    committed, \* the entry that a leader committed at each index
    lost,      \* the kinds of committed entries that a leader lost
    everLed,   \* the bootstrap voter sets of the clusters that had a leader
    faults,    \* deaths so far
    bounces,   \* step downs so far
    data       \* data entries written so far

procVars == <<up, gen, rid, running>>
raftVars == <<log, cur, voted, role, cidx, start, match>>
discVars == <<view, disc>>
ghostVars == <<committed, lost, everLed, faults, bounces, data>>
vars == <<procVars, raftVars, discVars, op, ghostVars>>

Addr == 1..NA
Gens == 0..MaxGen
Ids == Addr \X Gens
NoId == <<0, 0>>
NoCfg == [v |-> {}, nv |-> {}]
NoDisc == [kind |-> "none", set |-> {}]
NoOp == [kind |-> "none", step |-> "none", term |-> 0, idx |-> 0, at |-> 0,
         who |-> NoId, old |-> NoId]
Kinds == {"c", "n", "d", "x"}
NoEntry == [t |-> 0, v |-> {}, nv |-> {}, k |-> "x", cl |-> {}]
ZeroMatch == [x \in Ids |-> 0]
Idx == 1..MaxIdx

Steps == {"none", "jpin", "jpinw", "jchk", "jrm", "jrmw", "jadd", "jaddw",
          "ppin", "ppinw", "pchk", "padd", "pw",
          "rpin", "rpinw", "rchk", "radd", "raddw", "rcatch", "rrm", "rrmw",
          "rpro", "rprow", "xpin", "xpinw", "xchk", "xrm", "xrmw"}

Max(x, y) == IF x > y THEN x ELSE y
Min(x, y) == IF x < y THEN x ELSE y

Servers(c) == c.v \cup c.nv
\* cl is the bootstrap voter set of the cluster of the entry.  it is a ghost
\* field that names the cluster.
Entry(t, c, k, cl) == [t |-> t, v |-> c.v, nv |-> c.nv, k |-> k, cl |-> cl]
CfgOf(e) == [v |-> e.v, nv |-> e.nv]
LCfg(a) == IF log[a] = <<>> THEN NoCfg ELSE CfgOf(log[a][Len(log[a])])
\* the index of the latest configuration change, as hashicorp latestIndex.
LCI(a) == LET I == {i \in 1..Len(log[a]) : log[a][i].k = "c"} IN
          IF I = {} THEN 0 ELSE CHOOSE i \in I : \A j \in I : j <= i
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

TypeOK ==
    /\ up \in [Addr -> BOOLEAN]
    /\ gen \in [Addr -> Gens]
    /\ rid \in [Addr -> Ids]
    /\ running \in [Addr -> BOOLEAN]
    /\ \A a \in Addr : log[a] \in Seq([t : 0..MaxTerm, v : SUBSET Ids,
                                       nv : SUBSET Ids, k : Kinds,
                                       cl : SUBSET Ids])
    /\ cur \in [Addr -> 0..MaxTerm]
    /\ voted \in [Addr -> Ids \cup {NoId}]
    /\ role \in [Addr -> {"f", "l"}]
    /\ cidx \in [Addr -> 0..MaxIdx]
    /\ start \in [Addr -> 0..MaxIdx]
    /\ match \in [Addr -> [Ids -> 0..MaxIdx]]
    /\ view \in [Addr -> SUBSET Ids]
    /\ disc \in [Addr -> [kind : {"none", "boot", "join"}, set : SUBSET Ids]]
    /\ op \in [Addr -> [kind : {"none", "join", "promote", "replace", "prune"},
                        step : Steps, term : 0..MaxTerm, idx : 0..MaxIdx,
                        at : 0..MaxTerm, who : Ids \cup {NoId},
                        old : Ids \cup {NoId}]]
    /\ lost \subseteq Kinds
    /\ faults \in 0..MaxFaults
    /\ bounces \in 0..MaxBounces
    /\ data \in 0..MaxData

InitVoters == {<<a, 0>> : a \in 1..Target}
BootEntry(S) == Entry(0, [v |-> S, nv |-> {}], "c", S)
InitEntry ==
    LET V == {<<a, 0>> : a \in 1..(Target - 1)} IN
    IF StartDegraded
    THEN Entry(0, [v |-> V, nv |-> {<<a, 0>> : a \in Target..NA}], "c", V)
    ELSE BootEntry(InitVoters)

\* clusterfx refuses to start a process with this config.
Starts == ~(EmptySeeds /\ RejectEmptySeeds /\ Expect > 1)
Member0(a) == StartBootstrapped /\ (a <= Target \/ StartDegraded)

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
    /\ view = [a \in Addr |-> {}]
    /\ disc = [a \in Addr |-> NoDisc]
    /\ op = [a \in Addr |-> NoOp]
    /\ committed = [i \in Idx |-> IF StartBootstrapped /\ i = 1
                                   THEN InitEntry ELSE NoEntry]
    /\ lost = {}
    /\ everLed = {}
    /\ faults = 0
    /\ bounces = 0
    /\ data = 0

----------------------------------------------------------------------------
\* raft.

UpToDate(c, p) ==
    \/ LastTerm(c) > LastTerm(p)
    \/ LastTerm(c) = LastTerm(p) /\ Len(log[c]) >= Len(log[p])

\* the vote rule of the rpcGate.  "voter" grants only when the own raft ID is
\* a voter of the own latest configuration.  "member" also grants as a
\* nonvoter.  "memberaddr" is "member" when no other raft ID of the
\* configuration has the address of p.  "any" is hashicorp/raft alone.
VoteAllowed(p) ==
    LET Cp == LCfg(p) IN
    CASE VoteRule = "voter"      -> rid[p] \in Cp.v
      [] VoteRule = "member"     -> rid[p] \in Servers(Cp)
      [] VoteRule = "memberaddr" ->
            /\ rid[p] \in Servers(Cp)
            /\ ~\E s \in Servers(Cp) : s[1] = p /\ s /= rid[p]
      [] OTHER                   -> TRUE

\* requestVote of hashicorp/raft on the process p for the candidate c.
Grants(p, c, T) ==
    LET Cp == LCfg(p) IN
    /\ up[p]
    /\ running[p]
    /\ \/ T > cur[p]
       \/ T = cur[p] /\ role[p] /= "l" /\ voted[p] \in {NoId, rid[c]}
    /\ CandidateCheck /\ Servers(Cp) /= {} => rid[c] \in Cp.v
    /\ VoteAllowed(p)
    /\ UpToDate(c, p)

\* two processes with the same cluster ghost are in one cluster.
SameCluster(x, y) == Cl(x) /= {} /\ Cl(x) = Cl(y)

\* a live leader in the cluster of c that no process of that cluster with a
\* higher term deposed.  a leader of another cluster does not stop c.
LeaderExists(c) ==
    \E l \in Addr :
        /\ IsLdr(l)
        /\ SameCluster(l, c)
        /\ \A p \in Addr : up[p] /\ SameCluster(p, c) => cur[p] <= cur[l]

\* one election at term T.  G is the set of target IDs whose processes grant
\* the vote.  G is the smallest set that gives a majority with the vote of c.
ElectAt(c, G, T) ==
    LET C == LCfg(c)
        Gp == {x[1] : x \in G}
        n == Len(log[c])
    IN
    /\ up[c]
    /\ running[c]
    /\ role[c] /= "l"
    /\ rid[c] \in C.v
    /\ ~LeaderExists(c)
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
    /\ log' = [log EXCEPT ![c] = Append(@, Entry(T, C, "n", Cl(c)))]
    /\ cidx' = [p \in Addr |-> IF p \in Gp THEN 0 ELSE cidx[p]]
    /\ start' = [p \in Addr |-> IF p = c THEN n + 1
                               ELSE IF p \in Gp THEN 0 ELSE start[p]]
    /\ match' = [p \in Addr |-> IF p = c \/ p \in Gp THEN ZeroMatch
                               ELSE match[p]]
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
    /\ UNCHANGED <<procVars, discVars, op, committed, faults, bounces, data>>

\* a voter with a higher term rejects c, and c adopts that term and runs
\* again.  the second term choice models both elections in one step.
\* without it, c never wins when a voter has a higher term than c.
Elect(c, G) ==
    LET hi == {cur[c]} \cup {cur[x[1]] : x \in G}
        top == CHOOSE m \in hi : \A k \in hi : k <= m
    IN \E T \in {cur[c] + 1, top + 1} : ElectAt(c, G, T)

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

\* AppendEntries from the leader l to the target ID x with n entries.  the
\* process on the address of x answers with its own state.
AppendN(l, x, n) ==
    LET p == x[1]
        m == MatchPoint(p, l)
    IN
    /\ IsLdr(l)
    /\ x \in Servers(LCfg(l)) \ {rid[l]}
    /\ p /= l
    /\ up[p]
    /\ running[p]
    /\ IF cur[p] > cur[l]
       THEN /\ cur' = [cur EXCEPT ![l] = cur[p]]
            /\ voted' = [voted EXCEPT ![l] = NoId]
            /\ role' = [role EXCEPT ![l] = "f"]
            /\ cidx' = [cidx EXCEPT ![l] = 0]
            /\ start' = [start EXCEPT ![l] = 0]
            /\ match' = [match EXCEPT ![l] = ZeroMatch]
            /\ UNCHANGED log
       ELSE /\ cur' = [cur EXCEPT ![p] = cur[l]]
            /\ voted' = [voted EXCEPT ![p] =
                            IF cur[l] > cur[p] THEN NoId ELSE @]
            /\ role' = [role EXCEPT ![p] = "f"]
            /\ cidx' = [cidx EXCEPT ![p] = 0]
            /\ start' = [start EXCEPT ![p] = 0]
            /\ log' = [log EXCEPT ![p] =
                          Merge(p, m, SubSeq(log[l], m + 1, m + n))]
            /\ match' = [match EXCEPT ![p] = ZeroMatch, ![l][x] = Max(@, m + n)]
    /\ UNCHANGED <<procVars, discVars, op, ghostVars>>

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
        /\ UNCHANGED <<procVars, log, cur, voted, discVars, op,
                       everLed, faults, bounces, data>>

StepDown(l) ==
    /\ IsLdr(l)
    /\ bounces < MaxBounces
    /\ role' = [role EXCEPT ![l] = "f"]
    /\ cidx' = [cidx EXCEPT ![l] = 0]
    /\ start' = [start EXCEPT ![l] = 0]
    /\ match' = [match EXCEPT ![l] = ZeroMatch]
    /\ bounces' = bounces + 1
    /\ UNCHANGED <<procVars, log, cur, voted, discVars, op,
                   committed, lost, everLed, faults, data>>

WriteData(l) ==
    /\ IsLdr(l)
    /\ data < MaxData
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] =
                  Append(@, Entry(cur[l], LCfg(l), "d", Cl(l)))]
    /\ data' = data + 1
    /\ UNCHANGED <<procVars, cur, voted, role, cidx, start, match, discVars, op,
                   committed, lost, everLed, faults, bounces>>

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
    /\ faults' = faults + 1
    /\ op' = [op EXCEPT ![a] = NoOp]
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ UNCHANGED <<gen, rid, running, log, cur, voted, view,
                   committed, lost, everLed, bounces, data>>

\* the process comes back with its raft store.  a store with a term or a
\* log is existing state, and the process answers raft calls at once.
RestartDisk(a) ==
    /\ Starts
    /\ ~up[a]
    /\ up' = [up EXCEPT ![a] = TRUE]
    /\ running' = [running EXCEPT ![a] =
                      log[a] /= <<>> \/ cur[a] > 0 \/ ~StartLate]
    /\ UNCHANGED <<gen, rid, log, cur, voted, role, cidx, start, match,
                   discVars, op, ghostVars>>

\* the process comes back with an empty raft store.  with StaticPeers,
\* raftcoord.New bootstraps the static Peers again under the same raft ID.
RestartEmpty(a) ==
    /\ Starts
    /\ EmptyDisk
    /\ ~up[a]
    /\ gen[a] < MaxGen
    /\ up' = [up EXCEPT ![a] = TRUE]
    /\ gen' = [gen EXCEPT ![a] = @ + 1]
    /\ rid' = [rid EXCEPT ![a] = IF ReuseId THEN @ ELSE <<a, gen[a] + 1>>]
    /\ running' = [running EXCEPT ![a] = ~StartLate]
    /\ log' = [log EXCEPT ![a] =
                  IF StaticPeers THEN <<BootEntry(InitVoters)>> ELSE <<>>]
    /\ cur' = [cur EXCEPT ![a] = 0]
    /\ voted' = [voted EXCEPT ![a] = NoId]
    /\ view' = [view EXCEPT ![a] = {}]
    /\ UNCHANGED <<role, cidx, start, match, disc, op, ghostVars>>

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
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, discVars,
                   op, ghostVars>>

\* discoverOnce with b, a peer in a cluster.  bootstrapFromPeer copies the
\* latest configuration of b when it has the raft ID of a as a voter.  when it
\* has a as a nonvoter, a starts to answer raft calls.  otherwise a sends a
\* join request.
PeerStep(a, b) ==
    LET C == LCfg(b) IN
    /\ view' = [view EXCEPT ![a] = {}]
    /\ IF PeerBoot /\ rid[a] \in C.v /\ log[a] = <<>>
       THEN /\ log' = [log EXCEPT ![a] = <<Entry(0, C, "c", Cl(b))>>]
            /\ running' = [running EXCEPT ![a] = TRUE]
            /\ disc' = [disc EXCEPT ![a] = NoDisc]
       ELSE /\ running' = [running EXCEPT ![a] =
                              IF PeerBoot /\ rid[a] \in C.nv THEN TRUE ELSE @]
            /\ disc' = [disc EXCEPT ![a] = [kind |-> "join", set |-> {}]]
            /\ UNCHANGED log

\* one discoverOnce round.  R is the set of peers whose probe gets ok.
\* discoverLoop runs while the own latest configuration of the process does
\* not have its raft ID.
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
    /\ disc[a].kind = "none"
    /\ R \subseteq UpOthers(a)
    /\ ~StaticPeers
    /\ IF seen /= {}
       THEN \E b \in seen : PeerStep(a, b)
       ELSE IF failed /\ ~DropTimedOutProbes
       THEN /\ view' = [view EXCEPT ![a] = {}]
            /\ UNCHANGED <<disc, running, log>>
       ELSE /\ Expect > 0
            /\ view' = [view EXCEPT ![a] = fr]
            /\ disc' = [disc EXCEPT ![a] =
                   IF /\ Cardinality(fr) >= Expect
                      /\ rid[a] \in first
                      /\ agree
                   THEN [kind |-> "boot", set |-> first]
                   ELSE NoDisc]
            /\ UNCHANGED <<running, log>>
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, op,
                   ghostVars>>

ProbeAny(a) ==
    \E R \in IF ProbeFails THEN SUBSET UpOthers(a) ELSE {UpOthers(a)} :
        Probe(a, R)
ProbeGood(a) == Probe(a, UpOthers(a))

\* BootstrapCluster.  it fails on a process with a raft store.
ActBoot(a) ==
    /\ up[a]
    /\ disc[a].kind = "boot"
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ IF log[a] /= <<>>
       THEN UNCHANGED <<log, running>>
       ELSE Boot(a, disc[a].set)
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, view, op,
                   ghostVars>>

\* the join request reaches the leader L.  HandleJoin waits for voterOpSem
\* and a barrier, then addJoiningMember reads the configuration.  this is the
\* read step of the join.  every join pins a configuration index first.
\* with StartLate an accepted joiner starts to answer raft calls.
ActJoin(a) ==
    /\ up[a]
    /\ disc[a].kind = "join"
    /\ disc' = [disc EXCEPT ![a] = NoDisc]
    /\ IF (~\E L \in Addr : IsLdr(L)) \/ InCluster(a)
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
              /\ CASE n \in C.v ->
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
                   view, ghostVars>>

\* the replace loop prunes a nonvoter whose process is down or whose address
\* has a process with another raft ID.
PruneDead(id) == ~up[id[1]] \/ rid[id[1]] /= id

NewOp(a, kind, step, who, old) ==
    op' = [op EXCEPT ![a] =
              [kind |-> kind, step |-> step, term |-> cur[a], idx |-> 0,
               at |-> 0, who |-> who, old |-> old]]

\* the replace loop on the leader.  this is the read step of a prune, of a
\* promotion or of a replacement.  the loop promotes while the voter count
\* is below Target, and replaces a dead voter at Target voters or more.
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
       \/ /\ Cardinality(C.v) < Target
          /\ \E cand \in C.nv \ {me} :
                /\ Live(cand)
                /\ NewOp(a, "promote", "ppin", cand, NoId)
       \/ /\ Cardinality(C.v) >= Target
          /\ \E dead \in C.v \ {me}, cand \in C.nv :
                /\ ~Live(dead)
                /\ cand /= dead
                /\ Live(cand)
                /\ NewOp(a, "replace", "rpin", cand, dead)
    /\ UNCHANGED <<procVars, raftVars, discVars, ghostVars>>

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
                          Append(@, Entry(cur[a], nc, "c", Cl(a)))]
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
                Catch(a, pin /\ Cardinality(C.v) < Target /\ o.who \in C.nv,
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
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, discVars,
                   lost, everLed, faults, bounces, data>>

\* waitLearnerCaughtUp times out while the learner is live, and the
\* operation stops.  each timeout uses one of the MaxBounces disruptions.
OpTimeout(a) ==
    /\ up[a]
    /\ op[a].step \in {"pchk", "rcatch"}
    /\ bounces < MaxBounces
    /\ bounces' = bounces + 1
    /\ Abort(a)
    /\ UNCHANGED <<up, gen, rid, cur, voted, role, cidx, start, match, discVars,
                   lost, everLed, faults, data>>

----------------------------------------------------------------------------

Next ==
    \/ \E c \in Addr : \E G \in SUBSET (LCfg(c).v \ {rid[c]}) : Elect(c, G)
    \/ \E l \in Addr : \E x \in Servers(LCfg(l)) : AppendEntries(l, x)
    \/ \E l \in Addr : Commit(l) \/ StepDown(l) \/ WriteData(l)
    \/ \E a \in Addr :
          \/ Die(a)
          \/ Restart(a)
          \/ SoloBoot(a)
          \/ ProbeAny(a)
          \/ ActBoot(a)
          \/ ActJoin(a)
          \/ LoopStep(a)
          \/ OpStep(a)
          \/ OpTimeout(a)

Fairness ==
    /\ WF_vars(\E c \in Addr :
                \E G \in SUBSET (LCfg(c).v \ {rid[c]}) : Elect(c, G))
    /\ \A l \in Addr :
          /\ WF_vars(Commit(l))
          /\ \A x \in Ids : WF_vars(AppendAll(l, x))
    /\ \A a \in Addr :
          /\ WF_vars(Restart(a))
          /\ WF_vars(ProbeGood(a))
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
