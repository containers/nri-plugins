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

package main

// This file has the gofmbt model of the State and the planner that the
// on-line loop and the generator use. The planner has custom coverage
// (C1..C4) on top of the incremental coverage of gofmbt, a search with a
// budget, and coverage rounds.

import (
	"math/rand"
	"runtime/debug"
	"time"

	m "github.com/askervin/gofmbt/gofmbt"
)

// gofmbtVersion is the version of gofmbt in the binary. The headers and
// the log print it. It is the version in model/go.mod. If a go.work or a
// replace directive replaced gofmbt with a checkout, it is the path and
// version of the replacement.
var gofmbtVersion = func() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path != "github.com/askervin/gofmbt" {
				continue
			}
			if d.Replace != nil {
				return d.Replace.Path + "@" + d.Replace.Version
			}
			return d.Version
		}
	}
	return "unknown"
}()

// mbtModel is the gofmbt model. It has one gofmbt action for each action
// of the configuration, created once. An action is enabled in a state when
// State.next returns non-nil. StepsFrom loops over the action table
// directly. It uses no gofmbt Model and Transition closures. The planner
// walks a planWalk (canon.go). The planWalk caches the steps of the
// canonical states for one plan.
type mbtModel struct {
	cfg      *Config
	acts     []Act
	actions  []*m.Action
	all      []int // every action index
	forced   []int // settle, write and read: all a forced state allows
	byAction map[*m.Action]int
	byAct    map[Act]int
	formats  []string // C3: the format of each action
}

// actIndex returns the index of the action of a step.
func (mm *mbtModel) actIndex(st *m.Step) int { return mm.byAction[st.Action()] }

// newMbtModel returns the model of the configuration.
func newMbtModel(cfg *Config) *mbtModel {
	mm := &mbtModel{cfg: cfg, byAction: map[*m.Action]int{}, byAct: map[Act]int{}}
	for _, a := range allActs(cfg) {
		f, args := a.format(cfg)
		act := m.NewAction(f, args...)
		i := len(mm.acts)
		mm.byAction[act] = i
		mm.byAct[a] = i
		mm.acts = append(mm.acts, a)
		mm.actions = append(mm.actions, act)
		mm.all = append(mm.all, i)
		mm.formats = append(mm.formats, f)
		switch a.Verb {
		case VSettle, VWrite, VRead, VPWrite, VPRead, VHold, VUnhold, VPWipe:
			// A forced settle allows the synchronous actions too.
			mm.forced = append(mm.forced, i)
		}
	}
	return mm
}

// stepsOf returns the steps from a state in table order. If intern is not
// nil, it maps every end state to its canonical object.
func (mm *mbtModel) stepsOf(st *State, intern func(*State) *State) []*m.Step {
	idx := mm.all
	if st.forced() {
		idx = mm.forced
	}
	var steps []*m.Step
	for _, i := range idx {
		n := st.next(mm.acts[i])
		if n == nil {
			continue
		}
		if intern != nil {
			n = intern(n)
		}
		steps = append(steps, m.NewStep(st, mm.actions[i], n))
	}
	return steps
}

// StepsFrom implements gofmbt's Walkable without caching.
func (mm *mbtModel) StepsFrom(s m.State) []*m.Step { return mm.stepsOf(s.(*State), nil) }

// enabledActs returns the enabled actions of a state in table order.
func (mm *mbtModel) enabledActs(s *State) []Act {
	var out []Act
	for _, a := range mm.acts {
		if s.enabled(a) {
			out = append(out, a)
		}
	}
	return out
}

// planBudget limits one plan. Deadline is the end time, MaxPaths is the
// number of paths to evaluate, and Stop stops the search when it is
// closed.
type planBudget struct {
	Deadline time.Time     // zero: none
	MaxPaths int           // 0: none
	Stop     chan struct{} // closed: stop now
}

// planInfo tells how a plan went.
type planInfo struct {
	Depth    int  // depth completed
	Paths    int  // paths evaluated
	Increase int  // coverage increase of the path, 0 if none
	Reset    bool // a new coverage round was started
	Random   bool // no path increased coverage, so the step is random
	Elapsed  time.Duration
	States   int // canonical states in the cache of the plan (planWalk)
	Expanded int // number of those states whose steps were computed
}

// planner chooses steps by coverage.
type planner struct {
	mm     *mbtModel
	c      *m.Coverer
	depth  int
	rng    *rand.Rand
	nRound int
	cs     *covStrings
}

// covStrings are the coverage strings of the planner. They are computed
// in advance. Each action has its C1 names and C3 singles. Each pair of
// actions has its C3 strings. Each step and end state of a plan has its
// C1 lease chances, C2 and C4 strings. The coverage functions only look
// them up.
type covStrings struct {
	mm      *mbtModel
	w       [4]int     // the weights of C1..C4
	names   [][]string // C1: per action, weighed
	singles [][]string // C3: per action, weighed
	pairs   [][]string // C3: per (previous, current) action, with the singles of the current; filled lazily
	plan    *planStrings
}

// planStrings are the strings of the steps and states of one plan. The
// steps and the states of a planWalk do not change, and their strings are
// the same however the search reaches them. The planner drops them with
// the plan, like the planWalk.
type planStrings struct {
	walk    *planWalk            // the planner keeps strings while the walk keeps states
	step    map[*m.Step][]string // C1, C2, C4 of a step
	chances map[*State][]string  // C1: leaseChances of an end state, weighed
}

// newCovStrings returns the coverage strings of the model for a coverage.
func newCovStrings(mm *mbtModel, cov Coverage) *covStrings {
	cs := &covStrings{mm: mm, w: cov.W}
	n := len(mm.acts)
	cs.names = make([][]string, n)
	cs.singles = make([][]string, n)
	for i, a := range mm.acts {
		cs.names[i] = clip(c1Strings(mm.cfg, a, max(cov.W[0], 1)))
		// These are the single-action strings that gofmbt's
		// CoverActionFormatCombinations(2) makes, with the C3 weight.
		cs.singles[i] = clip(weigh(cov.W[2], "C3.", []string{mm.formats[i]}))
	}
	cs.pairs = make([][]string, n*n)
	return cs
}

// clip makes an append to xs copy it.
func clip(xs []string) []string { return xs[:len(xs):len(xs)] }

// startPlan starts the strings of a plan on a walk, and endPlan drops
// them. Outside a plan (MarkCovered), the strings of a step are computed
// every time. This also happens when the walk is full, because its new
// steps and states are not shared then.
func (cs *covStrings) startPlan(w *planWalk) {
	cs.plan = &planStrings{walk: w, step: map[*m.Step][]string{}, chances: map[*State][]string{}}
}

// endPlan drops the strings of the plan.
func (cs *covStrings) endPlan() { cs.plan = nil }

// stepStrings returns the C1, C2 and C4 strings of a step (window 1).
func (cs *covStrings) stepStrings(st *m.Step) []string {
	ps := cs.plan
	if ps == nil {
		return cs.computeStep(st)
	}
	if x, ok := ps.step[st]; ok {
		return x
	}
	x := cs.computeStep(st)
	if !ps.walk.full() {
		ps.step[st] = x
	}
	return x
}

// computeStep returns the C1, C2 and C4 strings of a step without a cache.
func (cs *covStrings) computeStep(st *m.Step) []string {
	i := cs.mm.actIndex(st)
	from, to := st.StartState().(*State), st.EndState().(*State)
	var out []string
	if cs.w[0] > 0 {
		out = cs.names[i]
		if ch := cs.chances(to); len(ch) > 0 {
			out = append(out, ch...) // the names are clipped, so this copies
		}
	}
	if w := cs.w[1]; w > 0 {
		if fc := faultContext(from, cs.mm.acts[i]); len(fc) > 0 {
			out = append(clip(out), weigh(w, "C2.", fc)...)
		}
		if cs.mm.acts[i].Verb == VSettle {
			// The settle shows the cpuset.mems of the containers (A40).
			out = append(clip(out), weigh(w, "C2.", memsStrings(to))...)
		}
	}
	if w := cs.w[3]; w > 0 {
		out = append(clip(out), weigh(w, "C4.", to.abstract())...)
	}
	return out
}

// chances returns the weighed leaseChances of an end state, from the plan
// cache when there is one.
func (cs *covStrings) chances(to *State) []string {
	ps := cs.plan
	if ps == nil {
		return weigh(cs.w[0], "", leaseChances(to))
	}
	if x, ok := ps.chances[to]; ok {
		return x
	}
	x := weigh(cs.w[0], "", leaseChances(to))
	if !ps.walk.full() {
		ps.chances[to] = x
	}
	return x
}

// pairStrings returns the C3 strings of the action cur after the action
// prev. A prev of -1 means that cur is the first step of the test.
func (cs *covStrings) pairStrings(prev, cur int) []string {
	if prev < 0 {
		return cs.singles[cur]
	}
	k := prev*len(cs.mm.acts) + cur
	if x := cs.pairs[k]; x != nil {
		return x
	}
	pair := cs.mm.formats[prev] + "\x00" + cs.mm.formats[cur]
	x := append(cs.singles[cur], weigh(cs.w[2], "C3.", []string{pair})...)
	cs.pairs[k] = x
	return x
}

// newPlanner returns the planner of the model for a coverage and a search
// depth. The seed and the randomness set how the planner chooses among
// equal paths.
func newPlanner(mm *mbtModel, cov Coverage, depth int, seed int64, randomness int) *planner {
	c := m.NewCoverer()
	cs := newCovStrings(mm, cov)
	// One function covers C1, C2 and C4 of a step, because the number
	// of new strings of a step does not depend on their order.
	if cov.on(1) || cov.on(2) || cov.on(4) {
		c.CoverSteps(1, func(steps m.Path) []string { return cs.stepStrings(steps[len(steps)-1]) })
	}
	if cov.on(3) {
		c.CoverSteps(2, func(steps m.Path) []string {
			prev := -1
			if len(steps) >= 2 {
				prev = mm.actIndex(steps[len(steps)-2])
			}
			return cs.pairStrings(prev, mm.actIndex(steps[len(steps)-1]))
		})
	}
	if w := cov.W[3]; w > 0 {
		c.CoverStartState(func(s m.State) []string { return weigh(w, "C4.", s.(*State).abstract()) })
	}
	if randomness > 0 {
		c.SetBestPathRandom(seed, randomness)
	}
	return &planner{mm: mm, c: c, depth: depth, rng: rand.New(rand.NewSource(seed)), nRound: 1, cs: cs}
}

// plan returns the next action from s: the first step of the best path of
// at most depth steps. If no path increases the coverage, it starts a new
// coverage round and searches again. If that fails too, it returns a
// random enabled action.
func (p *planner) plan(s *State, b planBudget) (Act, planInfo) {
	start := time.Now()
	info := planInfo{}
	// Both attempts share one cache, because the transitions do not
	// depend on the coverage.
	w := newPlanWalk(p.mm, s)
	p.cs.startPlan(w)
	defer p.cs.endPlan()
	for attempt := 0; attempt < 2; attempt++ {
		budget := m.SearchBudget{Deadline: b.Deadline, MaxPaths: b.MaxPaths}
		if b.MaxPaths > 0 {
			// MaxPaths is the budget of the whole plan, so the retry gets
			// what is left. It gets at least 1, because 0 means no limit
			// and the search of one step looks at its paths anyway.
			budget.MaxPaths = max(b.MaxPaths-info.Paths, 1)
		}
		if b.Stop != nil {
			budget.Stop = b.Stop
		}
		path, stats, si := p.c.BestPathWithBudget(w, s, p.depth, budget)
		info.Depth, info.Paths = si.Depth, info.Paths+si.Paths
		if len(path) > 0 {
			info.Increase = stats.MaxIncrease
			info.Elapsed = time.Since(start)
			info.States, info.Expanded = w.size()
			return p.mm.acts[p.mm.byAction[path[0].Action()]], info
		}
		if si.Depth < p.depth || attempt > 0 {
			break
		}
		// Nothing new within the depth, so start a new coverage round.
		p.c.ResetCoverage()
		p.nRound++
		info.Reset = true
	}
	info.Random = true
	info.Elapsed = time.Since(start)
	info.States, info.Expanded = w.size()
	return randomEnabled(p.mm, s, p.rng), info
}

// planAfter returns the step to plan after a step that is being executed
// and is not marked yet. It returns the second step of the best path of at
// most depth+1 steps from "from". The first step of that path is the
// predicted step (from, a, to). The last result is false if there is no
// such path.
func (p *planner) planAfter(from *State, a Act, to *State, b planBudget) (Act, planInfo, bool) {
	start := time.Now()
	budget := m.SearchBudget{Deadline: b.Deadline, MaxPaths: b.MaxPaths}
	if b.Stop != nil {
		budget.Stop = b.Stop
	}
	w := newPlanWalk(p.mm, from, to)
	p.cs.startPlan(w)
	defer p.cs.endPlan()
	path, stats, si := p.c.BestPathWithBudget(p.mm.forced1(w, from, a, to), from, p.depth+1, budget)
	info := planInfo{Depth: si.Depth - 1, Paths: si.Paths, Elapsed: time.Since(start)}
	info.States, info.Expanded = w.size()
	if len(path) < 2 {
		return Act{}, info, false
	}
	info.Increase = stats.MaxIncrease
	return p.mm.acts[p.mm.byAction[path[1].Action()]], info, true
}

// mark marks the step that happened as covered, with the end state that
// the observation decided.
func (p *planner) mark(from *State, a Act, to *State) {
	i, ok := p.mm.byAct[a]
	if !ok {
		return
	}
	p.c.MarkCovered(m.NewStep(from, p.mm.actions[i], to))
}

// coverage returns the number of covered strings in this round.
func (p *planner) coverage() int { return p.c.Coverage() }

// rounds returns the number of coverage rounds started.
func (p *planner) rounds() int { return p.nRound }

// forcedFirst is the walkable of planAfter. From the root it allows only
// the step that is being executed, and elsewhere it allows the steps of
// the inner walkable.
type forcedFirst struct {
	inner m.Walkable
	root  *State
	step  *m.Step
}

// StepsFrom implements gofmbt's Walkable.
func (f *forcedFirst) StepsFrom(s m.State) []*m.Step {
	if st, ok := s.(*State); ok && st == f.root {
		return []*m.Step{f.step}
	}
	return f.inner.StepsFrom(s)
}

// forced1 returns the walkable of planAfter over an inner walkable, which
// is a planWalk with from and to as roots.
func (mm *mbtModel) forced1(inner m.Walkable, from *State, a Act, to *State) *forcedFirst {
	return &forcedFirst{inner: inner, root: from, step: m.NewStep(from, mm.actions[mm.byAct[a]], to)}
}

// randomEnabled returns settle if the state is forced to settle, and a
// random enabled action otherwise.
func randomEnabled(mm *mbtModel, s *State, rng *rand.Rand) Act {
	acts := mm.enabledActs(s)
	if len(acts) == 0 {
		// This cannot happen. A slot can always be created when it is
		// absent, deleted when it is present, and settled when it is
		// unsettled.
		return Act{Verb: VSettle, Slot: -1, VM: VMAny, Pool: noPool}
	}
	if s.forced() {
		return Act{Verb: VSettle, Slot: -1, VM: VMAny, Pool: noPool}
	}
	return acts[rng.Intn(len(acts))]
}
