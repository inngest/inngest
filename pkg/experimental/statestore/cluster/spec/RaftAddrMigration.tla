--------------------------- MODULE RaftAddrMigration ---------------------------
(*
 * TLA+ specification of Raft persisted-store IP migration and Kubernetes pod IP
 * recycling in pkg/experimental/statestore/cluster/raftcoord (discover.go,
 * progress.go, raftcoord.go) on top of hashicorp/raft v1.7.3.
 *
 * Unlike RaftMembership.tla (which identifies servers by static address), this
 * spec decouples persistent Raft ServerID (s \in 1..NS) from mutable network
 * IP address (ip[s] \in 1..NIP) so a server can crash and restart with its
 * persisted Raft log/term/vote on a new IP or a dead server's recycled IP.
 *
 * Key safety mechanism modeled:
 *   - HashiCorp Raft delivers AppendEntries and RequestVote by target ServerAddress
 *     (IP) without verifying the destination ServerID. If a restarted node opens
 *     its RPC gate (joined = TRUE) while its local Raft config still records a
 *     different IP (staleAddr = TRUE), it can accept AppendEntries intended for a
 *     dead voter that previously held that recycled IP, causing the leader to
 *     commit entries without a real voter majority (committed data loss).
 *   - GateStaleAddr = TRUE models our fix: a server restarting with a stale local
 *     Raft address keeps joined = FALSE until the leader commits its UpdateAddr
 *     (evicting any dead occupant first when EvictDeadOccupant = TRUE).
 *
 * Run with everystate:
 *   everystate -workers 8 -config RaftAddrMigration.cfg RaftAddrMigration.tla
 *   everystate -workers 8 -config RaftAddrMigration_BugNoStaleGate.cfg RaftAddrMigration.tla
 *   everystate -workers 8 -config RaftAddrMigration_BugNoDeadEvict.cfg RaftAddrMigration.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
    NS,                 \* number of persistent Raft ServerIDs (1..Target voters, rest nonvoters)
    Target,             \* initial voter count (1..Target)
    NIP,                \* number of IP addresses in pool (1..NIP)
    MaxTerm,            \* max Raft term explored
    MaxIdx,             \* max Raft log length explored
    MaxFaults,          \* max server crashes
    MaxData,            \* max data entries written (0 or 1)
    MaxCuts,            \* max network partition injections
    AllowRecycle,       \* TRUE: restarted server may inherit a dead server's IP still in Raft config
    GateStaleAddr,      \* TRUE (code): joined starts FALSE when local Raft addr != current IP
    EvictDeadOccupant   \* TRUE (code): UpdateAddr safely evicts a dead occupant of target IP

ASSUME
    /\ NS \in Nat \ {0}
    /\ Target \in 2..NS
    /\ NIP >= NS
    /\ MaxTerm \in Nat \ {0}
    /\ MaxIdx \in Nat \ {0}
    /\ MaxFaults \in Nat
    /\ MaxData \in {0, 1}
    /\ MaxCuts \in Nat
    /\ AllowRecycle \in BOOLEAN
    /\ GateStaleAddr \in BOOLEAN
    /\ EvictDeadOccupant \in BOOLEAN

VARIABLES
    up,         \* [Servers -> BOOLEAN]: server process running
    ip,         \* [Servers -> IPs \cup {0}]: current listening IP (0 when down)
    joined,     \* [Servers -> BOOLEAN]: rpcGate.joined
    log,        \* [Servers -> Seq(Entry)]: persisted Raft log
    cur,        \* [Servers -> 0..MaxTerm]: persisted current term
    voted,      \* [Servers -> Servers \cup {0}]: persisted vote in cur
    role,       \* [Servers -> {"f", "l"}]: Raft role
    cidx,       \* [Servers -> 0..MaxIdx]: leader/follower commit index
    start,      \* [Servers -> 0..MaxIdx]: leader no-op index
    match,      \* [Servers -> [Servers -> 0..MaxIdx]]: leader match index per target ServerID
    cut,        \* SUBSET Servers: partitioned servers
    committed,  \* [1..MaxIdx -> Entry \cup {NoEntry}]: ghost committed entries
    lost,       \* SUBSET {"c", "d"}: ghost kinds of committed entries lost on election
    faults,     \* 0..MaxFaults
    cutsUsed,   \* 0..MaxCuts
    data        \* 0..MaxData

vars == <<up, ip, joined, log, cur, voted, role, cidx, start, match, cut,
          committed, lost, faults, cutsUsed, data>>

Servers == 1..NS
IPs == 1..NIP
Idx == 1..MaxIdx
ZeroMatch == [x \in Servers |-> 0]

InitCfg ==
    [role |-> [s \in Servers |-> IF s <= Target THEN "v" ELSE "nv"],
     addr |-> [s \in Servers |-> s]]

Entry(t, cfg, k) == [t |-> t, cfg |-> cfg, k |-> k]
NoEntry == [t |-> 0, cfg |-> [role |-> [s \in Servers |-> "out"],
                              addr |-> [s \in Servers |-> 0]], k |-> "x"]

InitEntry == Entry(0, InitCfg, "c")

Voters(cfg) == {s \in Servers : cfg.role[s] = "v"}
Members(cfg) == {s \in Servers : cfg.role[s] /= "out"}

LastCfg(s) == log[s][Len(log[s])].cfg
LastTerm(s) == log[s][Len(log[s])].t
LastCfgIdx(s) ==
    LET I == {i \in 1..Len(log[s]) : log[s][i].k = "c"} IN
    CHOOSE i \in I : \A j \in I : j <= i

IsLdr(s) == up[s] /\ role[s] = "l"
Stable(s) == LastCfgIdx(s) <= cidx[s] /\ cidx[s] >= start[s]

\* Live server currently listening on address a (at most one by UniqueLiveIPs).
HolderOf(a) == {p \in Servers : up[p] /\ ip[p] = a}

DupAddr(cfg) ==
    \E x, y \in Members(cfg) : x /= y /\ cfg.addr[x] = cfg.addr[y]

SelfStale(s) ==
    /\ up[s]
    /\ s \in Members(LastCfg(s))
    /\ LastCfg(s).addr[s] /= ip[s]

\* Matches RaftCoordinator.selfMayVote().
VoteAllowed(p) ==
    LET C == LastCfg(p) IN
    /\ p \in Members(C)
    /\ ~\E o \in Members(C) : o /= p /\ C.addr[o] = ip[p]

UpToDate(c, p) ==
    \/ LastTerm(c) > LastTerm(p)
    \/ LastTerm(c) = LastTerm(p) /\ Len(log[c]) >= Len(log[p])

Init ==
    /\ up = [s \in Servers |-> TRUE]
    /\ ip = [s \in Servers |-> s]
    /\ joined = [s \in Servers |-> TRUE]
    /\ log = [s \in Servers |-> <<InitEntry>>]
    /\ cur = [s \in Servers |-> 0]
    /\ voted = [s \in Servers |-> 0]
    /\ role = [s \in Servers |-> "f"]
    /\ cidx = [s \in Servers |-> 1]
    /\ start = [s \in Servers |-> 0]
    /\ match = [s \in Servers |-> ZeroMatch]
    /\ cut = {}
    /\ committed = [i \in Idx |-> IF i = 1 THEN InitEntry ELSE NoEntry]
    /\ lost = {}
    /\ faults = 0
    /\ cutsUsed = 0
    /\ data = 0

----------------------------------------------------------------------------
\* Faults: crash, restart with new or recycled IP, partition, heal.

Die(s) ==
    /\ up[s]
    /\ faults < MaxFaults
    /\ up' = [up EXCEPT ![s] = FALSE]
    /\ ip' = [ip EXCEPT ![s] = 0]
    /\ joined' = [joined EXCEPT ![s] = FALSE]
    /\ role' = [role EXCEPT ![s] = "f"]
    /\ cidx' = [cidx EXCEPT ![s] = 0]
    /\ start' = [start EXCEPT ![s] = 0]
    /\ match' = [match EXCEPT ![s] = ZeroMatch]
    /\ cut' = cut \ {s}
    /\ faults' = faults + 1
    /\ UNCHANGED <<log, cur, voted, committed, lost, cutsUsed, data>>

\* Dead server s restarts with its persisted log, cur, and voted on newIP.
\* No currently live server can listen on newIP. When AllowRecycle is TRUE,
\* newIP may still be listed in Raft config under another dead server.
RestartOnIP(s, newIP) ==
    LET stale == (s \in Members(LastCfg(s))) /\ (LastCfg(s).addr[s] /= newIP)
    IN
    /\ ~up[s]
    /\ newIP \in IPs
    /\ HolderOf(newIP) = {}
    /\ ~AllowRecycle => ~\E l \in Servers :
           IsLdr(l) /\ \E o \in Members(LastCfg(l)) : o /= s /\ LastCfg(l).addr[o] = newIP
    /\ up' = [up EXCEPT ![s] = TRUE]
    /\ ip' = [ip EXCEPT ![s] = newIP]
    /\ joined' = [joined EXCEPT ![s] = IF GateStaleAddr THEN ~stale ELSE TRUE]
    /\ role' = [role EXCEPT ![s] = "f"]
    /\ cidx' = [cidx EXCEPT ![s] = 0]
    /\ start' = [start EXCEPT ![s] = 0]
    /\ match' = [match EXCEPT ![s] = ZeroMatch]
    /\ UNCHANGED <<log, cur, voted, cut, committed, lost, faults, cutsUsed, data>>

Cut(s) ==
    /\ up[s]
    /\ s \notin cut
    /\ cutsUsed < MaxCuts
    /\ cut' = cut \cup {s}
    /\ cutsUsed' = cutsUsed + 1
    /\ UNCHANGED <<up, ip, joined, log, cur, voted, role, cidx, start, match,
                   committed, lost, faults, data>>

Heal(s) ==
    /\ s \in cut
    /\ cut' = cut \ {s}
    /\ UNCHANGED <<up, ip, joined, log, cur, voted, role, cidx, start, match,
                   committed, lost, faults, cutsUsed, data>>

----------------------------------------------------------------------------
\* Raft consensus: election, AppendEntries by target IP, commit, data write.

Grants(p, c, T) ==
    /\ up[p]
    /\ joined[p]
    /\ p \notin cut
    /\ \/ T > cur[p]
       \/ T = cur[p] /\ role[p] /= "l" /\ voted[p] \in {0, c}
    /\ VoteAllowed(p)
    /\ UpToDate(c, p)

Elect(c, G) ==
    LET C == LastCfg(c)
        V == Voters(C)
        n == Len(log[c])
        \* Each target voter x in G is contacted at C.addr[x].
        TargetHolders == {p \in Servers : \E x \in G : up[p] /\ ip[p] = C.addr[x]}
        HiTerms == {cur[c]} \cup {cur[p] : p \in TargetHolders}
        T == (CHOOSE m \in HiTerms : \A k \in HiTerms : k <= m) + 1
    IN
    /\ up[c]
    /\ c \notin cut
    /\ role[c] /= "l"
    /\ c \in V
    /\ T <= MaxTerm
    /\ n < MaxIdx
    /\ G \subseteq V \ {c}
    /\ 2 * (Cardinality(G) + 1) > Cardinality(V)
    /\ 2 * Cardinality(G) <= Cardinality(V)
    /\ \A x \in G :
           /\ C.addr[x] /= ip[c]
           /\ \E p \in Servers : up[p] /\ ip[p] = C.addr[x] /\ p /= c /\ Grants(p, c, T)
    /\ cur' = [p \in Servers |-> IF p = c \/ p \in TargetHolders THEN T ELSE cur[p]]
    /\ voted' = [p \in Servers |-> IF p = c \/ p \in TargetHolders THEN c ELSE voted[p]]
    /\ role' = [p \in Servers |-> IF p = c THEN "l"
                                  ELSE IF p \in TargetHolders THEN "f" ELSE role[p]]
    /\ log' = [log EXCEPT ![c] = Append(@, Entry(T, C, "n"))]
    /\ cidx' = [p \in Servers |-> IF p \in TargetHolders THEN 0 ELSE cidx[p]]
    /\ start' = [p \in Servers |-> IF p = c THEN n + 1
                                   ELSE IF p \in TargetHolders THEN 0 ELSE start[p]]
    /\ match' = [p \in Servers |-> IF p = c \/ p \in TargetHolders THEN ZeroMatch
                                   ELSE match[p]]
    /\ lost' = lost \cup
           {committed[i].k :
               i \in {j \in 2..MaxIdx :
                        /\ committed[j] /= NoEntry
                        /\ (j > n \/ log[c][j] /= committed[j])}}
    /\ UNCHANGED <<up, ip, joined, cut, committed, faults, cutsUsed, data>>

\* Leader l sends AppendEntries for targetID to address LastCfg(l).addr[targetID].
\* HashiCorp Raft does not verify the receiver's ServerID, so whichever live
\* process p listens on that IP and has joined[p] = TRUE handles and acks it!
AppendEntries(l, targetID) ==
    LET C == LastCfg(l)
        a == C.addr[targetID]
    IN
    /\ IsLdr(l)
    /\ l \notin cut
    /\ targetID \in Members(C) \ {l}
    /\ \E p \in Servers :
           /\ up[p]
           /\ ip[p] = a
           /\ joined[p]
           /\ p \notin cut
           /\ cur[p] <= cur[l]
           /\ cur' = [cur EXCEPT ![p] = cur[l]]
           /\ voted' = [voted EXCEPT ![p] = IF cur[p] < cur[l] THEN 0 ELSE @]
           /\ role' = [role EXCEPT ![p] = "f"]
           /\ log' = [log EXCEPT ![p] = log[l]]
           /\ cidx' = [cidx EXCEPT ![p] = IF cidx[l] > @ THEN cidx[l] ELSE @]
           /\ match' = [match EXCEPT ![l][targetID] = Len(log[l])]
    /\ UNCHANGED <<up, ip, joined, start, cut, committed, lost, faults, cutsUsed, data>>

Commit(l) ==
    LET C == LastCfg(l)
        V == Voters(C)
        n == Len(log[l])
        Matches(v, i) == (v = l) \/ (match[l][v] >= i)
    IN
    /\ IsLdr(l)
    /\ \E i \in (cidx[l] + 1)..n :
           /\ log[l][i].t = cur[l]
           /\ 2 * Cardinality({v \in V : Matches(v, i)}) > Cardinality(V)
           /\ cidx' = [cidx EXCEPT ![l] = i]
           /\ committed' = [j \in Idx |->
                                IF j > cidx[l] /\ j <= i /\ committed[j] = NoEntry
                                THEN log[l][j] ELSE committed[j]]
           /\ lost' = lost \cup
                  {committed[j].k :
                      j \in {k \in (cidx[l] + 1)..i :
                               committed[k] /= NoEntry /\ committed[k] /= log[l][k]}}
    /\ UNCHANGED <<up, ip, joined, log, cur, voted, role, start, match, cut,
                   faults, cutsUsed, data>>

WriteData(l) ==
    /\ IsLdr(l)
    /\ Stable(l)
    /\ data < MaxData
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] = Append(@, Entry(cur[l], LastCfg(l), "d"))]
    /\ data' = data + 1
    /\ UNCHANGED <<up, ip, joined, cur, voted, role, cidx, start, match, cut,
                   committed, lost, faults, cutsUsed>>

----------------------------------------------------------------------------
\* Address migration & dead-occupant eviction (discover.go: updateMemberRaftAddr,
\* tryUpdateSelfRaftAddr, rejoinIfRemoved).

\* Step 1 of UpdateAddr when another dead server occupies ip[s]: leader evicts
\* the dead occupant (never evicting leader, never reducing voters below 2).
EvictOccupantForUpdate(l, s, occ) ==
    LET C == LastCfg(l)
        nc == [role |-> [C.role EXCEPT ![occ] = "out"],
               addr |-> [C.addr EXCEPT ![occ] = 0]]
    IN
    /\ EvictDeadOccupant
    /\ IsLdr(l)
    /\ Stable(l)
    /\ up[s]
    /\ s \in Members(C)
    /\ C.addr[s] /= ip[s]
    /\ occ \in Members(C)
    /\ occ /= s
    /\ occ /= l
    /\ C.addr[occ] = ip[s]
    /\ ~up[occ]
    /\ C.role[occ] = "v" => Cardinality(Voters(C)) > 2
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] = Append(@, Entry(cur[l], nc, "c"))]
    /\ UNCHANGED <<up, ip, joined, cur, voted, role, cidx, start, match, cut,
                   committed, lost, faults, cutsUsed, data>>

\* Step 2 of UpdateAddr (and leader SelfUpdate): leader commits AddVoter or
\* AddNonvoter for s with its new ip[s] while keeping s's suffrage unchanged.
UpdateMemberAddr(l, s) ==
    LET C == LastCfg(l)
        nc == [role |-> C.role,
               addr |-> [C.addr EXCEPT ![s] = ip[s]]]
    IN
    /\ IsLdr(l)
    /\ Stable(l)
    /\ up[s]
    /\ s \in Members(C)
    /\ C.addr[s] /= ip[s]
    /\ ~\E o \in Members(C) : o /= s /\ C.addr[o] = ip[s]
    /\ ~DupAddr(nc)
    /\ Len(log[l]) < MaxIdx
    /\ log' = [log EXCEPT ![l] = Append(@, Entry(cur[l], nc, "c"))]
    /\ UNCHANGED <<up, ip, joined, cur, voted, role, cidx, start, match, cut,
                   committed, lost, faults, cutsUsed, data>>

\* Once a live leader has committed s's current IP (with no conflicting occupant),
\* s receives JoinReply{OK: true} (or observes itself at ip[s] in DiscoverReply)
\* and opens its rpcGate (joined' = TRUE).
OpenGateOnUpdated(l, s) ==
    LET C == LastCfg(l) IN
    /\ IsLdr(l)
    /\ Stable(l)
    /\ up[s]
    /\ ~joined[s]
    /\ s \in Members(C)
    /\ C.addr[s] = ip[s]
    /\ ~\E o \in Members(C) : o /= s /\ C.addr[o] = ip[s]
    /\ joined' = [joined EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<up, ip, log, cur, voted, role, cidx, start, match, cut,
                   committed, lost, faults, cutsUsed, data>>

----------------------------------------------------------------------------

Next ==
    \/ \E s \in Servers : Die(s) \/ Cut(s) \/ Heal(s)
    \/ \E s \in Servers, a \in IPs : RestartOnIP(s, a)
    \/ \E c \in Servers, G \in SUBSET Servers : Elect(c, G)
    \/ \E l \in Servers, x \in Servers : AppendEntries(l, x)
    \/ \E l \in Servers : Commit(l) \/ WriteData(l)
    \/ \E l \in Servers, s \in Servers, occ \in Servers : EvictOccupantForUpdate(l, s, occ)
    \/ \E l \in Servers, s \in Servers : UpdateMemberAddr(l, s) \/ OpenGateOnUpdated(l, s)

Fairness ==
    /\ \A s \in Servers : WF_vars(Heal(s))
    /\ \A c \in Servers, G \in SUBSET Servers : WF_vars(Elect(c, G))
    /\ \A l \in Servers :
           /\ WF_vars(Commit(l))
           /\ \A x \in Servers : WF_vars(AppendEntries(l, x))
           /\ \A s \in Servers :
                  /\ WF_vars(UpdateMemberAddr(l, s))
                  /\ WF_vars(OpenGateOnUpdated(l, s))
                  /\ \A occ \in Servers : WF_vars(EvictOccupantForUpdate(l, s, occ))

Spec == Init /\ [][Next]_vars /\ Fairness

----------------------------------------------------------------------------
\* Invariants & Liveness

TypeOK ==
    /\ up \in [Servers -> BOOLEAN]
    /\ ip \in [Servers -> IPs \cup {0}]
    /\ joined \in [Servers -> BOOLEAN]
    /\ cur \in [Servers -> 0..MaxTerm]
    /\ voted \in [Servers -> Servers \cup {0}]
    /\ role \in [Servers -> {"f", "l"}]
    /\ cidx \in [Servers -> 0..MaxIdx]
    /\ start \in [Servers -> 0..MaxIdx]
    /\ cut \subseteq Servers
    /\ lost \subseteq {"c", "d", "n"}
    /\ faults \in 0..MaxFaults
    /\ cutsUsed \in 0..MaxCuts
    /\ data \in 0..MaxData

UniqueLiveIPs ==
    \A s1, s2 \in Servers : (up[s1] /\ up[s2] /\ s1 /= s2) => ip[s1] /= ip[s2]

ElectionSafety ==
    \A s1, s2 \in Servers : (IsLdr(s1) /\ IsLdr(s2) /\ cur[s1] = cur[s2]) => s1 = s2

NoCommittedConfigLost == "c" \notin lost
NoCommittedDataLost == "d" \notin lost

UniqueCommittedAddrs ==
    \A i \in Idx : committed[i].k = "c" => ~DupAddr(committed[i].cfg)

VotersInRange ==
    \A i \in Idx : committed[i].k = "c" =>
        Cardinality(Voters(committed[i].cfg)) \in 2..Target

\* Every live server that is still in the leader's configuration has its
\* current IP reflected in the committed configuration and has its gate open.
LiveMembersUpdated ==
    \E l \in Servers :
        /\ IsLdr(l)
        /\ Stable(l)
        /\ \A s \in Servers :
               (up[s] /\ s \in Members(LastCfg(l))) =>
                   /\ LastCfg(l).addr[s] = ip[s]
                   /\ joined[s]
                   /\ LastCfg(s) = LastCfg(l)

\* A Raft leader can commit UpdateAddr/RemoveServer only when it is undeposed
\* and a majority of voters in its current configuration are live, reachable at
\* their configured IPs, and at a term <= cur[l].
QuorumAtConfiguredIPs ==
    \E l \in Servers :
        /\ IsLdr(l)
        /\ LET C == LastCfg(l)
               V == Voters(C)
               Reachable == {v \in V : /\ up[v]
                                       /\ ip[v] = C.addr[v]
                                       /\ joined[v]
                                       /\ v \notin cut
                                       /\ cur[v] <= cur[l]}
           IN 2 * Cardinality(Reachable) > Cardinality(V)

\* Two live servers simultaneously swapping each other's configured literal IPs
\* forms a cycle that cannot be broken without evicting a live server; DNS
\* hostnames (rafttls) avoid literal-IP swaps altogether.
LiveIPSwapCycle ==
    \E l \in Servers :
        /\ IsLdr(l)
        /\ LET C == LastCfg(l) IN
           \E s, o \in Members(C) :
               /\ s /= o /\ up[s] /\ up[o]
               /\ C.addr[o] = ip[s]

\* Liveness: whenever an undeposed leader has quorum at configured IPs, there is
\* no simultaneous live-server literal-IP swap cycle, and MaxIdx is not reached,
\* all live members (including those inheriting a dead server's recycled IP)
\* converge to their current IPs with open RPC gates.
Liveness ==
    <>[](\/ LiveMembersUpdated
         \/ ~QuorumAtConfiguredIPs
         \/ LiveIPSwapCycle
         \/ \E s \in Servers : Len(log[s]) = MaxIdx)

=============================================================================
