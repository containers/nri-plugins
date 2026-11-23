// Copyright The NRI Plugins Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package fsm holds the transition tables of state fields as data. A row
// of a table has the fields from, to, trigger, guard and effects. The
// package also has the functions that check and apply the rows.
//
// A table is either applied or observed. The states of an applied table,
// such as the records of a driver, change only through Apply. Apply
// refuses a transition that has no row, including a step that keeps the
// state. The states of an observed table, such as the kernel's objects,
// are only read. Check tells whether an observed change is a row of the
// table, and it always allows an unchanged state.
package fsm

import (
	"errors"
	"fmt"
	"slices"
)

// Trigger names the action or the event that causes a transition.
type Trigger string

// AnyTrigger is the trigger of an observation. An observation does not
// know what caused a change, so AnyTrigger matches the rows of all
// triggers.
const AnyTrigger Trigger = ""

// Transition is one row of a transition table. An object in one of the
// From states goes to To, or stays in its state if Stays is set. This
// happens when one of Triggers fires as When says and Guard holds. Effects
// tells what else the transition does. A row of an observed table may have
// no Triggers, because When says what changes the state.
type Transition[S comparable] struct {
	From     []S
	To       S
	Stays    bool
	Triggers []Trigger
	When     string
	Guard    string
	Effects  string
}

// Refusal is a set of transitions that a table refuses on purpose. It
// covers the transitions from a state in From to a state in To (to every
// state if To is empty) on every trigger except those in Except. Why gives
// the reason. A refusal is documentation only. Apply and Check refuse
// these transitions anyway, because the table has no row for them.
type Refusal[S comparable] struct {
	From   []S
	To     []S
	Except []Trigger
	Why    string
}

// Table is the transition table of one state field of an object. It has
// the states and the transitions of the field. Observed tells that the
// states are only observed (Check) and never applied (Apply).
type Table[S comparable] struct {
	Object   string
	Field    string
	Observed bool
	States   []S
	Rows     []Transition[S]
	Refused  []Refusal[S]
}

// List returns its arguments as a slice, for the states of a row or a
// table.
func List[S any](values ...S) []S {
	return values
}

// ErrTransition is the error that a TransitionError matches with
// errors.Is.
var ErrTransition = errors.New("transition not in the table")

// TransitionError is the error for a transition that a table does not
// allow.
type TransitionError struct {
	Object, Field string
	From, To      string
	// Trigger is the trigger of the transition, AnyTrigger for an
	// observation.
	Trigger Trigger
	// Why is the reason for the refusal if the reason is not just a
	// missing row.
	Why string
}

// Error returns the refused transition as text.
func (e *TransitionError) Error() string {
	on := ""
	if e.Trigger != AnyTrigger {
		on = " on " + string(e.Trigger)
	}
	why := ErrTransition.Error()
	if e.Why != "" {
		why = e.Why
	}
	return fmt.Sprintf("%s.%s: %s -> %s%s: %s", e.Object, e.Field, e.From, e.To, on, why)
}

// Is returns true if target is ErrTransition.
func (e *TransitionError) Is(target error) bool {
	return target == ErrTransition
}

// row returns the index of the first row that takes from to to on
// trigger, -1 if there is none.
func (t *Table[S]) row(from, to S, trigger Trigger) int {
	for i := range t.Rows {
		r := &t.Rows[i]
		if !slices.Contains(r.From, from) {
			continue
		}
		if trigger != AnyTrigger && !slices.Contains(r.Triggers, trigger) {
			continue
		}
		if (r.Stays && to == from) || (!r.Stays && to == r.To) {
			return i
		}
	}
	return -1
}

// Allows returns true if the table has a row that takes from to to on
// trigger. AnyTrigger matches every row.
func (t *Table[S]) Allows(from, to S, trigger Trigger) bool {
	return t.row(from, to, trigger) >= 0
}

// Check returns nil if the table has the transition from -> to on trigger,
// or if the table is observed and the state is unchanged. Otherwise it
// returns a *TransitionError. AnyTrigger matches every row.
func (t *Table[S]) Check(from, to S, trigger Trigger) error {
	if (t.Observed && from == to) || t.Allows(from, to, trigger) {
		return nil
	}
	return t.refusal(from, to, trigger, "")
}

// refusal returns a *TransitionError for from -> to on trigger.
func (t *Table[S]) refusal(from, to S, trigger Trigger, why string) error {
	return &TransitionError{
		Object:  t.Object,
		Field:   t.Field,
		From:    fmt.Sprint(from),
		To:      fmt.Sprint(to),
		Trigger: trigger,
		Why:     why,
	}
}

// Apply sets *state to to if the table has a row that takes *state to to
// on trigger, and counts the row (see CountRows). A step that keeps the
// state needs a row too. Apply returns a *TransitionError and leaves
// *state unchanged if no row has the transition, if trigger is AnyTrigger
// or if the table is observed.
func Apply[S comparable](t *Table[S], state *S, to S, trigger Trigger) error {
	switch {
	case t.Observed:
		return t.refusal(*state, to, trigger, "the states of the table are observed, never applied")
	case trigger == AnyTrigger:
		return t.refusal(*state, to, trigger, "a transition is applied on a trigger")
	}
	i := t.row(*state, to, trigger)
	if i < 0 {
		return t.refusal(*state, to, trigger, "")
	}
	if c := counting.Load(); c != nil {
		c.add(t.Object, t.Field, i)
	}
	*state = to
	return nil
}
