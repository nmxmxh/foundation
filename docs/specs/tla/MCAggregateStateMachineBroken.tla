------------------ MODULE MCAggregateStateMachineBroken ----------------------
EXTENDS Integers, Sequences, FiniteSets, TLC

\* NEGATIVE CONTROL for AggregateStateMachine.
\*
\* Reuses the real spec and injects one bad transition: a commit without the
\* idempotency guard, as a store with neither the lookup nor the unique index
\* would do. A retry after a lost acknowledgement then appends the command a
\* second time, so NoDoubleApply MUST be violated.

CONSTANTS c1, c2, c3

Cmds == {c1, c2, c3}
Delta == [c \in Cmds |-> CASE c = c1 -> 2 [] c = c2 -> -1 [] OTHER -> -2]
MaxLog == 3

VARIABLES log, version, balance, outbox, acked, rejected, rversion, rbalance

INSTANCE AggregateStateMachine

\* Commit without the c \notin LogCmds guard (the injected bug).
BadCommit(c) ==
  /\ Len(log) < MaxLog
  /\ balance + Delta[c] >= 0
  /\ log' = Append(log, c)
  /\ outbox' = Append(outbox, c)
  /\ version' = version + 1
  /\ balance' = balance + Delta[c]
  /\ UNCHANGED <<acked, rejected, rversion, rbalance>>

BrokenNext == Next \/ \E c \in Cmds : BadCommit(c)

BrokenSpec == Init /\ [][BrokenNext]_vars

==============================================================================
