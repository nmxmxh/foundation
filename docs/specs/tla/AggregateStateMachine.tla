------------------------ MODULE AggregateStateMachine ------------------------
EXTENDS Integers, Sequences, FiniteSets

\* One aggregate of the statemachine lane (server-kit/go/statemachine).
\*
\* Visible state: the event stream (log), the state row (version, balance), and
\* the outbox copies. Hidden state: which commands the clients saw acknowledged
\* or rejected, and one follower replica (rversion, rbalance).
\*
\* A command is an ID with a balance delta. Commit runs decide on the current
\* row and writes the event, the row, and the outbox copy in one transaction.
\* The idempotency guard refuses a command that is already in the log, so a
\* client may retry after a lost acknowledgement. A follower applies the next
\* event of the stream, or resyncs from the row; a duplicate or out-of-order
\* delivery changes nothing, so Follow models only the steps that apply.
\*
\* Trace validation: AggregateStateMachine traces recorded by the Go DST suite
\* must be behaviors of Spec. See statemachine.WriteTLATrace.

CONSTANTS
  Cmds,    \* the command IDs
  Delta,   \* Delta[c] is the balance change of command c
  MaxLog   \* bounds the log, so the model is finite

VARIABLES log, version, balance, outbox, acked, rejected, rversion, rbalance

vars == <<log, version, balance, outbox, acked, rejected, rversion, rbalance>>

\* FoldSeq(s, n) is the balance after the first n events of s: the replay.
RECURSIVE FoldSeq(_, _)
FoldSeq(s, n) == IF n = 0 THEN 0 ELSE FoldSeq(s, n - 1) + Delta[s[n]]

LogCmds == {log[i] : i \in 1..Len(log)}

TypeOK ==
  /\ log \in Seq(Cmds)
  /\ version \in Nat
  /\ balance \in Int
  /\ outbox \in Seq(Cmds)
  /\ acked \subseteq Cmds
  /\ rejected \subseteq Cmds
  /\ rversion \in Nat
  /\ rbalance \in Int

Init ==
  /\ log = <<>>
  /\ version = 0
  /\ balance = 0
  /\ outbox = <<>>
  /\ acked = {}
  /\ rejected = {}
  /\ rversion = 0
  /\ rbalance = 0

Commit(c) ==
  /\ c \notin LogCmds
  /\ Len(log) < MaxLog
  /\ balance + Delta[c] >= 0
  /\ log' = Append(log, c)
  /\ outbox' = Append(outbox, c)
  /\ version' = version + 1
  /\ balance' = balance + Delta[c]
  /\ UNCHANGED <<acked, rejected, rversion, rbalance>>

\* The client hears success. A retry of a committed command also ends here.
Ack(c) ==
  /\ c \in LogCmds
  /\ c \notin acked
  /\ acked' = acked \cup {c}
  /\ UNCHANGED <<log, version, balance, outbox, rejected, rversion, rbalance>>

\* Decide refuses the command on the current row. Nothing is written.
Reject(c) ==
  /\ c \notin LogCmds
  /\ c \notin rejected
  /\ balance + Delta[c] < 0
  /\ rejected' = rejected \cup {c}
  /\ UNCHANGED <<log, version, balance, outbox, acked, rversion, rbalance>>

\* The follower applies the next event in version order.
Follow ==
  /\ rversion < Len(log)
  /\ rversion' = rversion + 1
  /\ rbalance' = rbalance + Delta[log[rversion + 1]]
  /\ UNCHANGED <<log, version, balance, outbox, acked, rejected>>

\* The follower found a gap and copied the row.
Resync ==
  /\ <<rversion, rbalance>> # <<version, balance>>
  /\ rversion' = version
  /\ rbalance' = balance
  /\ UNCHANGED <<log, version, balance, outbox, acked, rejected>>

Next ==
  \/ \E c \in Cmds : Commit(c) \/ Ack(c) \/ Reject(c)
  \/ Follow
  \/ Resync

Spec == Init /\ [][Next]_vars

\* ---------------------------------------------------------------------------
\* Invariants.

\* A command is applied at most once, whatever the retries.
NoDoubleApply == \A i, j \in 1..Len(log) : i # j => log[i] # log[j]

\* The stored row equals a replay of the stream.
RowIsFold == version = Len(log) /\ balance = FoldSeq(log, Len(log))

\* The outbox is written in the same transaction, so it equals the stream.
OutboxEqualsLog == outbox = log

\* Every prefix of the stream keeps the balance at zero or above.
PrefixNonNegative == \A n \in 0..Len(log) : FoldSeq(log, n) >= 0

\* An acknowledged command is in the stream.
AckedApplied == acked \subseteq LogCmds

\* The follower state is a replay of a prefix of the stream.
FollowerIsPrefix == rversion <= Len(log) /\ rbalance = FoldSeq(log, rversion)

Safety ==
  /\ NoDoubleApply
  /\ RowIsFold
  /\ OutboxEqualsLog
  /\ PrefixNonNegative
  /\ AckedApplied
  /\ FollowerIsPrefix

THEOREM Spec => [](TypeOK /\ Safety)

==============================================================================
