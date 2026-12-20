package statemachine

import (
	"context"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

// The ledger is the test aggregate: an account that never goes below zero.

type Account struct {
	Open    bool   `json:"open"`
	Owner   string `json:"owner,omitempty"`
	Balance int64  `json:"balance"`
}

type LedgerCommand struct {
	Open     string
	Deposit  int64
	Withdraw int64
	Burst    int // Burst asks for that many one-unit deposits in one command.
	Panic    bool
}

type LedgerEvent interface {
	Event
	ledgerEvent()
}

type Opened struct {
	Owner string `json:"owner"`
}

type Deposited struct {
	Amount int64 `json:"amount"`
}

type Withdrawn struct {
	Amount int64 `json:"amount"`
}

func (*Opened) EventType() string    { return "account:opened:success" }
func (*Deposited) EventType() string { return "account:deposited:success" }
func (*Withdrawn) EventType() string { return "account:withdrawn:success" }
func (*Opened) ledgerEvent()         {}
func (*Deposited) ledgerEvent()      {}
func (*Withdrawn) ledgerEvent()      {}

// maxLedgerBurst bounds Burst. The Rust reference ledger uses the same bound.
const maxLedgerBurst = 1024

func decideLedger(state Account, cmd LedgerCommand) ([]LedgerEvent, error) {
	switch {
	case cmd.Panic:
		panic("decide failed")
	case cmd.Open != "":
		if state.Open {
			return nil, domainerr.Conflict("already_open", "the account is already open")
		}
		return []LedgerEvent{&Opened{Owner: cmd.Open}}, nil
	case !state.Open:
		return nil, domainerr.Validation("not_open", "the account is not open")
	case cmd.Burst > maxLedgerBurst:
		return nil, domainerr.Validation("too_many_events", "a burst is limited to 1024 deposits")
	case cmd.Burst > 0:
		out := make([]LedgerEvent, 0, cmd.Burst)
		for range cmd.Burst {
			out = append(out, &Deposited{Amount: 1})
		}
		return out, nil
	case cmd.Deposit > 0:
		return []LedgerEvent{&Deposited{Amount: cmd.Deposit}}, nil
	case cmd.Withdraw > 0:
		if cmd.Withdraw > state.Balance {
			return nil, domainerr.Validation("insufficient_funds", "the balance is too low")
		}
		return []LedgerEvent{&Withdrawn{Amount: cmd.Withdraw}}, nil
	default:
		return nil, nil
	}
}

func evolveLedger(state Account, ev LedgerEvent) Account {
	switch e := ev.(type) {
	case *Opened:
		state.Open, state.Owner = true, e.Owner
	case *Deposited:
		state.Balance += e.Amount
	case *Withdrawn:
		state.Balance -= e.Amount
	}
	return state
}

func ledgerMachine() Machine[Account, LedgerCommand, LedgerEvent] {
	return Machine[Account, LedgerCommand, LedgerEvent]{
		Type:    "account",
		Initial: func() Account { return Account{} },
		Decide:  decideLedger,
		Evolve:  evolveLedger,
		Events: map[string]func() LedgerEvent{
			"account:opened:success":    func() LedgerEvent { return &Opened{} },
			"account:deposited:success": func() LedgerEvent { return &Deposited{} },
			"account:withdrawn:success": func() LedgerEvent { return &Withdrawn{} },
		},
	}
}

// tenantCtx returns a context with a tenant, a correlation ID, and an optional idempotency key.
func tenantCtx(org, correlation, idempotency string) context.Context {
	ctx := security.ContextWithOrganizationID(context.Background(), org)
	md := metadata.FromContext(ctx)
	md.CorrelationID = correlation
	md.IdempotencyKey = idempotency
	return metadata.IntoContext(ctx, md)
}

func newLedger(t *testing.T, store Store, opts Options) *Runner[Account, LedgerCommand, LedgerEvent] {
	t.Helper()
	r, err := NewRunner(ledgerMachine(), store, opts)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}

func mustExecute(t *testing.T, r *Runner[Account, LedgerCommand, LedgerEvent], ctx context.Context, id string,
	cmd LedgerCommand) Result[Account] {
	t.Helper()
	res, err := r.Execute(ctx, id, cmd)
	if err != nil {
		t.Fatalf("Execute %+v: %v", cmd, err)
	}
	return res
}
