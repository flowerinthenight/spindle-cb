--------------------------- MODULE spindle_tla ---------------------------
EXTENDS Integers, FiniteSets

CONSTANTS
    Nodes,      \* Set of worker nodes/pods competing for the lock
    Duration,   \* Lease duration in logical ticks
    Epsilon     \* Max ClockBound half-width (earliest >= now - Epsilon, latest <= now + Epsilon)

VARIABLES
    db_token,         \* Monotonic BIGINT fencing token in PostgreSQL; 0 = row absent
    db_owner,         \* Current lock holder id in PostgreSQL; 0 = none
    db_lease_until,   \* Lease expiry timestamp in PostgreSQL; 0 = released/absent
    node_token,       \* Token locally held by each node (0 = none)
    node_lease_until, \* Local lease expiry bound believed by each node (0 = none)
    node_is_leader,   \* Whether node currently believes it holds active leadership
    clock_synced,     \* Whether node's ClockBound daemon reports SYNCHRONIZED
    now               \* True physical time (unknown to DB; only bracketed by ClockBound)

vars == <<
    db_token, db_owner, db_lease_until,
    node_token, node_lease_until, node_is_leader,
    clock_synced, now
>>

\* Valid ClockBound [earliest, latest] bounds around true physical time t.
\* ClockBound guarantees: earliest <= t <= latest.
ValidEarliest(t) == IF t > Epsilon THEN (t - Epsilon)..t ELSE 1..t
ValidLatest(t)   == t..(t + Epsilon)

\* A node is effectively active as leader at true time 'now' if it has not
\* stepped down and its local ClockBound latest check (cb.Latest < lease_until)
\* could still pass (since now <= cb.Latest, now < lease_until is necessary).
ActiveLeader(n) ==
    node_is_leader[n] /\ now < node_lease_until[n]

-----------------------------------------------------------------------------
\* Initial State: PostgreSQL row absent, all clocks synchronized, time starts at 1.
Init ==
    /\ db_token = 0
    /\ db_owner = 0
    /\ db_lease_until = 0
    /\ node_token = [n \in Nodes |-> 0]
    /\ node_lease_until = [n \in Nodes |-> 0]
    /\ node_is_leader = [n \in Nodes |-> FALSE]
    /\ clock_synced = [n \in Nodes |-> TRUE]
    /\ now = 1

\* True physical time advances by 1 tick.
AdvanceTime ==
    /\ now' = now + 1
    /\ UNCHANGED <<
        db_token, db_owner, db_lease_until,
        node_token, node_lease_until, node_is_leader,
        clock_synced
       >>

\* ClockBound daemon on node n loses or regains synchronization.
\* On loss of sync, a synchronized check fails closed and drops leadership.
ToggleClockSync(n) ==
    /\ clock_synced' = [clock_synced EXCEPT ![n] = ~clock_synced[n]]
    /\ UNCHANGED <<
        db_token, db_owner, db_lease_until,
        node_token, node_lease_until, node_is_leader,
        now
       >>

\* Local StepDown: Node observes its ClockBound clock is unsynchronized, OR
\* its ClockBound Latest has reached/passed its local lease expiry.
StepDown(n) ==
    /\ node_is_leader[n]
    /\ \/ ~clock_synced[n]
       \/ \E l \in ValidLatest(now) : l >= node_lease_until[n]
    /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
    /\ node_token' = [node_token EXCEPT ![n] = 0]
    /\ UNCHANGED <<db_token, db_owner, db_lease_until, clock_synced, now>>

\* Initial Acquisition: Row does not exist yet (db_token = 0).
\* Maps to: INSERT INTO locktable (name, owner, token, lease_until)
\*          VALUES ($1, $2, 1, $new_lease) ON CONFLICT ...
\* Models reading ClockBound before the RPC and verifying after the RPC.
AttemptInitialLock(n) ==
    /\ ~node_is_leader[n]
    /\ clock_synced[n]
    /\ db_token = 0
    /\ \E l_before \in ValidLatest(now), l_after \in ValidLatest(now) :
        LET new_lease == l_before + Duration IN
        /\ db_token' = 1
        /\ db_owner' = n
        /\ db_lease_until' = new_lease
        /\ IF l_after < new_lease
           THEN /\ node_token' = [node_token EXCEPT ![n] = 1]
                /\ node_lease_until' = [node_lease_until EXCEPT ![n] = new_lease]
                /\ node_is_leader' = [node_is_leader EXCEPT ![n] = TRUE]
           ELSE /\ node_token' = [node_token EXCEPT ![n] = 0]
                /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
                /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<clock_synced, now>>

\* Takeover (or re-acquisition after graceful release):
\* Maps to: INSERT INTO locktable ... ON CONFLICT (name) DO UPDATE
\*          SET owner = EXCLUDED.owner,
\*              token = locktable.token + 1,
\*              lease_until = EXCLUDED.lease_until
\*          WHERE locktable.owner = EXCLUDED.owner
\*             OR locktable.lease_until <= $earliest
\*          RETURNING token
\* Notice: PostgreSQL's own server clock is NEVER read.
AttemptTakeover(n) ==
    /\ ~node_is_leader[n]
    /\ clock_synced[n]
    /\ db_token > 0
    /\ \E e_before \in ValidEarliest(now),
          l_before \in ValidLatest(now),
          l_after  \in ValidLatest(now) :
        /\ (db_owner = n \/ db_lease_until <= e_before)
        /\ LET new_tok   == db_token + 1
               new_lease == l_before + Duration IN
           /\ db_token' = new_tok
           /\ db_owner' = n
           /\ db_lease_until' = new_lease
           /\ IF l_after < new_lease
              THEN /\ node_token' = [node_token EXCEPT ![n] = new_tok]
                   /\ node_lease_until' = [node_lease_until EXCEPT ![n] = new_lease]
                   /\ node_is_leader' = [node_is_leader EXCEPT ![n] = TRUE]
              ELSE /\ node_token' = [node_token EXCEPT ![n] = 0]
                   /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
                   /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<clock_synced, now>>

\* Heartbeat: Active leader renews its lease with an atomic CAS on (owner, token)
\* and confirms the lease has not expired according to ClockBound.
\* Maps to: UPDATE locktable
\*          SET token = token + 1, lease_until = $new_lease
\*          WHERE name = $1 AND owner = $2 AND token = $3 AND lease_until > $earliest
\*          RETURNING token
Heartbeat(n) ==
    /\ node_is_leader[n]
    /\ clock_synced[n]
    /\ node_token[n] > 0
    /\ db_token = node_token[n]
    /\ db_owner = n
    /\ \E e_before \in ValidEarliest(now),
          l_before \in ValidLatest(now),
          l_after  \in ValidLatest(now) :
        /\ l_before < node_lease_until[n]    \* Local pre-check: lease still valid
        /\ db_lease_until > e_before         \* DB CAS check: not expired/released
        /\ LET new_tok   == db_token + 1
               new_lease == l_before + Duration IN
           /\ db_token' = new_tok
           /\ db_owner' = n
           /\ db_lease_until' = new_lease
           /\ IF l_after < new_lease
              THEN /\ node_token' = [node_token EXCEPT ![n] = new_tok]
                   /\ node_lease_until' = [node_lease_until EXCEPT ![n] = new_lease]
                   /\ node_is_leader' = [node_is_leader EXCEPT ![n] = TRUE]
              ELSE /\ node_token' = [node_token EXCEPT ![n] = 0]
                   /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
                   /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<clock_synced, now>>

\* HeartbeatSuperseded: Leader attempts heartbeat after another node took over
\* (db_token # node_token[n] or db_owner # n); DB returns 0 rows (ErrTokenSuperseded)
\* and node immediately drops leadership.
HeartbeatSuperseded(n) ==
    /\ node_is_leader[n]
    /\ (db_token # node_token[n] \/ db_owner # n \/ db_lease_until = 0)
    /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
    /\ node_token' = [node_token EXCEPT ![n] = 0]
    /\ UNCHANGED <<db_token, db_owner, db_lease_until, clock_synced, now>>

\* Graceful Release: Leader cancels its leader context FIRST, then expires the
\* row in place while incrementing token (never DELETE, so token never resets).
\* Maps to: UPDATE locktable SET lease_until = 0, token = token + 1
\*          WHERE name = $1 AND owner = $2 AND token = $3
Release(n) ==
    /\ node_is_leader[n]
    /\ node_token[n] > 0
    /\ node_is_leader' = [node_is_leader EXCEPT ![n] = FALSE]
    /\ node_lease_until' = [node_lease_until EXCEPT ![n] = 0]
    /\ node_token' = [node_token EXCEPT ![n] = 0]
    /\ IF db_token = node_token[n] /\ db_owner = n
       THEN /\ db_token' = db_token + 1
            /\ db_lease_until' = 0
            /\ UNCHANGED db_owner
       ELSE UNCHANGED <<db_token, db_owner, db_lease_until>>
    /\ UNCHANGED <<clock_synced, now>>

\* Next-state relation.
Next ==
    \/ AdvanceTime
    \/ \E n \in Nodes : ToggleClockSync(n)
    \/ \E n \in Nodes : StepDown(n)
    \/ \E n \in Nodes : AttemptInitialLock(n)
    \/ \E n \in Nodes : AttemptTakeover(n)
    \/ \E n \in Nodes : Heartbeat(n)
    \/ \E n \in Nodes : HeartbeatSuperseded(n)
    \/ \E n \in Nodes : Release(n)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

\* 1. Unique Fencing Tokens:
\* No two distinct nodes ever hold the same active fencing token.
UniqueTokens ==
    \A n1, n2 \in Nodes :
        (n1 # n2 /\ node_token[n1] > 0 /\ node_token[n2] > 0)
        => node_token[n1] # node_token[n2]

\* 2. Single Global DB Leader Authority:
\* At any point in time, the database token matches at most ONE node's token.
AtMostOneDBLeader ==
    \A n1, n2 \in Nodes :
        (n1 # n2 /\ node_token[n1] > 0 /\ node_token[n2] > 0)
        => ~(db_token = node_token[n1] /\ db_token = node_token[n2])

\* 3. Token Monotonicity:
\* The database token is always >= any locally held token.
ValidDBToken ==
    \A n \in Nodes :
        node_token[n] > 0 => db_token >= node_token[n]

\* 4. TrueTime / ClockBound Real-Time Mutual Exclusion:
\* At any instant of true physical time 'now', at most ONE node can
\* simultaneously believe it holds an unexpired lease, regardless of
\* ClockBound uncertainty (Epsilon) and completely independent of DB time.
MutualExclusion ==
    \A n1, n2 \in Nodes :
        (n1 # n2) => ~(ActiveLeader(n1) /\ ActiveLeader(n2))

\* 5. Monotonic DB Token Action Property:
\* db_token never decreases, even across graceful releases.
MonotonicDBToken == [][db_token' >= db_token]_vars

-----------------------------------------------------------------------------
\* TLC Model Checking Constraints
MaxTime == now <= 10
MaxToken == db_token <= 8

=============================================================================
