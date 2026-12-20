--------------------- MODULE MCAggregateStateMachine -------------------------
EXTENDS Integers, Sequences, FiniteSets, TLC

\* Finite model instance of AggregateStateMachine. Three commands: a deposit
\* and two withdrawals that cannot both succeed, so Reject is reachable and the
\* order of commits matters. MaxLog bounds the log.

CONSTANTS c1, c2, c3

Cmds == {c1, c2, c3}
Delta == [c \in Cmds |-> CASE c = c1 -> 2 [] c = c2 -> -1 [] OTHER -> -2]
MaxLog == 3

VARIABLES log, version, balance, outbox, acked, rejected, rversion, rbalance

INSTANCE AggregateStateMachine

==============================================================================
