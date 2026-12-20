package statemachine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
)

// VectorFormat is the version of the conformance vector file layout.
const VectorFormat = 1

// VectorSet is a set of conformance vectors for one machine. Another implementation of the
// same machine, for example a Rust/WASM transition in the browser, must reproduce every step.
// Values are JSON. Implementations compare them as canonical JSON, so key order and number
// spelling do not count.
type VectorSet struct {
	Machine string          `json:"machine"`
	Format  int             `json:"format"`
	Initial json.RawMessage `json:"initial"`
	Cases   []VectorCase    `json:"cases"`
}

// VectorCase is one command script that starts from the Initial state.
type VectorCase struct {
	Name  string       `json:"name"`
	Steps []VectorStep `json:"steps"`
}

// VectorStep is one command and its expected result. A step has events or a rejection code.
// State is the state after the step. A rejection leaves the state unchanged.
type VectorStep struct {
	Command json.RawMessage `json:"command"`
	Events  []VectorEvent   `json:"events,omitempty"`
	Reject  string          `json:"reject,omitempty"`
	State   json.RawMessage `json:"state"`
}

// VectorEvent is one expected event: its type and its JSON payload.
type VectorEvent struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// VectorScript names a list of commands. RecordVectors runs it from the Initial state.
type VectorScript[C any] struct {
	Name     string
	Commands []C
}

// ErrVectorMismatch reports a machine that does not reproduce a vector.
var ErrVectorMismatch = errors.New("statemachine: vector mismatch")

// RecordVectors runs each script on machine and records every step. The machine must use
// the JSON codec, and each rejection must carry a domainerr code, because other runtimes
// compare the code and not the message.
func RecordVectors[S, C any, E Event](machine Machine[S, C, E], scripts []VectorScript[C]) (VectorSet, error) {
	if err := checkVectorMachine(machine); err != nil {
		return VectorSet{}, err
	}
	initial, err := json.Marshal(machine.Initial())
	if err != nil {
		return VectorSet{}, fmt.Errorf("statemachine %s: encode initial state: %w", machine.Type, err)
	}
	set := VectorSet{Machine: machine.Type, Format: VectorFormat, Initial: initial}
	for _, script := range scripts {
		vc, err := recordCase(machine, script)
		if err != nil {
			return VectorSet{}, err
		}
		set.Cases = append(set.Cases, vc)
	}
	return set, nil
}

func checkVectorMachine[S, C any, E Event](machine Machine[S, C, E]) error {
	if err := machine.Validate(); err != nil {
		return err
	}
	if machine.codec().Encoding() != (JSONCodec[E]{}).Encoding() {
		return fmt.Errorf("statemachine %s: vectors need the JSON codec", machine.Type)
	}
	return nil
}

func recordCase[S, C any, E Event](machine Machine[S, C, E], script VectorScript[C]) (VectorCase, error) {
	vc := VectorCase{Name: script.Name}
	state := machine.Initial()
	for i, command := range script.Commands {
		rawCommand, err := json.Marshal(command)
		if err != nil {
			return VectorCase{}, fmt.Errorf("vector %s step %d: encode command: %w", script.Name, i, err)
		}
		step := VectorStep{Command: rawCommand}
		evs, next, err := machine.Step(state, command)
		if err != nil {
			code := rejectionCode(err)
			if code == "" || errors.Is(err, ErrDecidePanic) {
				return VectorCase{}, fmt.Errorf("vector %s step %d: a rejection needs a domainerr code: %w", script.Name, i, err)
			}
			step.Reject = code
		} else {
			if step.Events, err = vectorEvents(machine, evs); err != nil {
				return VectorCase{}, fmt.Errorf("vector %s step %d: %w", script.Name, i, err)
			}
			state = next
		}
		if step.State, err = json.Marshal(state); err != nil {
			return VectorCase{}, fmt.Errorf("vector %s step %d: encode state: %w", script.Name, i, err)
		}
		vc.Steps = append(vc.Steps, step)
	}
	return vc, nil
}

func vectorEvents[S, C any, E Event](machine Machine[S, C, E], evs []E) ([]VectorEvent, error) {
	out := make([]VectorEvent, 0, len(evs))
	for _, ev := range evs {
		eventType, payload, err := machine.encodeEvent(ev)
		if err != nil {
			return nil, err
		}
		out = append(out, VectorEvent{Type: eventType, Payload: payload})
	}
	return out, nil
}

// CheckVectors runs every vector on machine and returns the first difference, wrapped in
// ErrVectorMismatch. Use it to prove that a Go machine still matches a recorded vector file.
func CheckVectors[S, C any, E Event](machine Machine[S, C, E], set VectorSet) error {
	if err := checkVectorMachine(machine); err != nil {
		return err
	}
	if set.Machine != machine.Type || set.Format != VectorFormat {
		return fmt.Errorf("%w: file is for %s format %d, machine is %s format %d", ErrVectorMismatch,
			set.Machine, set.Format, machine.Type, VectorFormat)
	}
	initial, err := json.Marshal(machine.Initial())
	if err != nil {
		return err
	}
	if err := sameVectorJSON("initial state", set.Initial, initial); err != nil {
		return err
	}
	for _, vc := range set.Cases {
		state := machine.Initial()
		for i, step := range vc.Steps {
			next, err := checkStep(machine, state, step)
			if err != nil {
				return fmt.Errorf("vector %s step %d: %w", vc.Name, i, err)
			}
			state = next
		}
	}
	return nil
}

func checkStep[S, C any, E Event](machine Machine[S, C, E], state S, step VectorStep) (S, error) {
	var command C
	if err := json.Unmarshal(step.Command, &command); err != nil {
		return state, fmt.Errorf("decode command: %w", err)
	}
	evs, next, err := machine.Step(state, command)
	switch {
	case err != nil && step.Reject == "":
		return state, fmt.Errorf("%w: unexpected rejection %v", ErrVectorMismatch, err)
	case err != nil && rejectionCode(err) != step.Reject:
		return state, fmt.Errorf("%w: rejection %q, want %q", ErrVectorMismatch, rejectionCode(err), step.Reject)
	case err == nil && step.Reject != "":
		return state, fmt.Errorf("%w: accepted, want rejection %q", ErrVectorMismatch, step.Reject)
	case err == nil:
		got, err := vectorEvents(machine, evs)
		if err != nil {
			return state, err
		}
		if err := sameVectorEvents(got, step.Events); err != nil {
			return state, err
		}
		state = next
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return state, err
	}
	return state, sameVectorJSON("state", step.State, raw)
}

func sameVectorEvents(got, want []VectorEvent) error {
	if len(got) != len(want) {
		return fmt.Errorf("%w: %d events, want %d", ErrVectorMismatch, len(got), len(want))
	}
	for i := range got {
		if got[i].Type != want[i].Type {
			return fmt.Errorf("%w: event %d type %s, want %s", ErrVectorMismatch, i, got[i].Type, want[i].Type)
		}
		if err := sameVectorJSON(fmt.Sprintf("event %d payload", i), want[i].Payload, got[i].Payload); err != nil {
			return err
		}
	}
	return nil
}

func sameVectorJSON(what string, want, got []byte) error {
	same, err := sameJSON(want, got)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrVectorMismatch, what, err)
	}
	if !same {
		return fmt.Errorf("%w: %s is %s, want %s", ErrVectorMismatch, what, clip(got), clip(want))
	}
	return nil
}

// rejectionCode returns the domainerr code of err, or an empty string for an error without one.
// domainerr.CodeOf returns "unknown_error" for such an error, which would hide a missing code.
func rejectionCode(err error) string {
	typed, ok := errors.AsType[*domainerr.Error](err)
	if !ok || typed == nil {
		return ""
	}
	return strings.TrimSpace(typed.Code)
}
