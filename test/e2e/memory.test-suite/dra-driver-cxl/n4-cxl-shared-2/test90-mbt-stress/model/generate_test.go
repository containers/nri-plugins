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

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// generateScript returns the script that generate writes for the options
// and the steps of "from".
func generateScript(t *testing.T, o runOpts, from []stepLine) string {
	t.Helper()
	var b bytes.Buffer
	if err := generate(o, from, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// runScript runs a generated script on the simulated SUT sm, as
// code.var.sh does. Every step must have an expectation (A14). Every
// expectation must hold without adoption.
func runScript(t *testing.T, cfg *Config, script string, sm *sim) {
	t.Helper()
	g, err := parseGenScript(script)
	if err != nil {
		t.Fatal(err)
	}
	last := g.Expects[len(g.Steps)]
	if last == nil || !last.Final {
		t.Fatalf("the last settle is not the final teardown expectation")
	}
	for i, line := range g.Steps {
		n := i + 1
		a, err := parseAct(cfg, line)
		if err != nil {
			t.Fatalf("step %d: %v", n, err)
		}
		e := g.Expects[n]
		if e == nil {
			t.Fatalf("step %d %s: no expectation (A14)", n, line)
		}
		if _, err := e.state(); err != nil {
			t.Fatalf("step %d: %v", n, err)
		}
		d := sm.do(n, a)
		if a.Verb == VSettle {
			js, _ := json.Marshal(sm.observe(n, 1))
			obs, _, err := parseObservedFile(js)
			if err != nil {
				t.Fatal(err)
			}
			if v := checkSettle(e, obs); v.Status != VOK {
				t.Fatalf("step %d settle: %s\n%s", n, v.Msg, strings.Join(v.Diffs, "\n"))
			}
			continue
		}
		if v := checkDone(e, d); v.Status != VOK {
			t.Fatalf("step %d %s: %s", n, line, v.Msg)
		}
	}
}

// TestGenerateAgainstSim tests that generated scripts are deterministic.
// It also tests that every expectation in them holds on the simulated
// SUT. The test covers the profiles, the fencing modes and node-reboot.
func TestGenerateAgainstSim(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		seed          int64
		steps, short  int           // the number of steps, and the number under -short
		set           func(*Config) // sets the mode of the run
		has           []string      // texts that the script must have
	}{
		{"small", "small", 1, 150, 30, nil, nil},
		{"full", "full", 2, 80, 10, nil, nil},
		{"tiny", "tiny", 3, 150, 30, nil, nil},
		{"fencing none", "full", 20, 100, 10, func(c *Config) { c.Fencing = FencingNone }, []string{`"fencing":"none"`}},
		{"fencing switch", "full", 21, 100, 10, func(c *Config) { c.Fencing = FencingSwitch }, []string{" fencing-switch\n", `"fencing":"none"`}},
		{"node-reboot", "small", 1, 40, 40, func(c *Config) { c.Reboot = RebootGuest }, []string{" node-reboot vm"}},
		{"pmem", "pmem", 4, 60, 10, nil, nil},
		{"fullp", "fullp", 4, 60, 8, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := size(tc.steps, tc.short)
			o := genOpts(t, tc.profile, steps, tc.seed)
			if tc.set != nil {
				tc.set(o.cfg)
			}
			script := generateScript(t, o, nil)
			if again := generateScript(t, o, nil); again != script {
				t.Fatalf("two scripts of one seed differ")
			}
			g, err := parseGenScript(script)
			if err != nil {
				t.Fatal(err)
			}
			if len(g.Steps) < steps || g.Steps[0] != "settle" || g.Steps[len(g.Steps)-1] != "settle" {
				t.Fatalf("%d steps", len(g.Steps))
			}
			for _, x := range tc.has {
				if !strings.Contains(script, x) {
					t.Fatalf("no %q in the script", x)
				}
			}
			runScript(t, o.cfg, script, newSim(o.cfg, tc.seed))
		})
	}
	if generateScript(t, genOpts(t, "small", 60, 12), nil) == generateScript(t, genOpts(t, "small", 60, 11), nil) {
		t.Fatalf("two seeds, the same script")
	}
}

// TestGenerateFrom tests that --from with the steps of an on-line run
// follows what the run adopted (A35). The script must pass every
// expectation when it runs on an SUT that behaves like the SUT of the run,
// also when the SUT makes other lease IDs and namespace UUIDs.
func TestGenerateFrom(t *testing.T) {
	for _, tc := range []struct {
		profile string
		seed    int64
		id      string // an item of an identity that the run must adopt
	}{{"small", 4, ""}, {"full", 4, ""}, {"full", 9, ""}, {"tiny", 1, "lease="}, {"pmem", 4, "puuid="}} {
		t.Run(fmt.Sprintf("%s-%d", tc.profile, tc.seed), func(t *testing.T) {
			o := testOpts(t, tc.profile, 60, 1, false)
			sm := newSim(o.cfg, tc.seed)
			if logs, err := runSim(t, o, sm); err != nil {
				t.Fatalf("%v\n%s", err, logs)
			}
			data, err := os.ReadFile(filepath.Join(o.outDir, "mbt-steps.txt"))
			if err != nil {
				t.Fatal(err)
			}
			lines, _ := readSteps(string(data))
			if !strings.Contains(string(data), "#adopt ") {
				t.Fatalf("no adoption records:\n%s", data)
			}
			adopted := 0
			for _, l := range lines {
				if l.Adopt != "" {
					adopted++
				}
			}
			if tc.profile == "full" && adopted == 0 {
				t.Fatalf("nothing adopted: the test does not test --from")
			}
			if tc.id != "" && !strings.Contains(string(data), " "+tc.id) {
				t.Fatalf("no %s item: the test does not test the identities", tc.id)
			}
			t.Logf("%d steps, %d with adoption items", len(lines), adopted)
			g := genOpts(t, tc.profile, 0, 1)
			g.cfg.Online = true
			if err := g.cfg.loadProfile(tc.profile); err != nil {
				t.Fatal(err)
			}
			script := generateScript(t, g, lines)
			gs, _ := parseGenScript(script)
			var acts []string
			for _, l := range lines {
				acts = append(acts, l.Action)
			}
			if strings.Join(gs.Steps, "\n") != strings.Join(acts, "\n") {
				t.Fatalf("--from changed the steps")
			}
			runScript(t, g.cfg, script, newSim(g.cfg, tc.seed))
			// A new run of the steps makes other identities.
			other := newSim(g.cfg, tc.seed)
			other.leaseSeq, other.uuidSeq = 500, 500
			runScript(t, g.cfg, script, other)
			// Without the records, the generation stops at the first open
			// choice. It follows the issue order where nothing is open.
			var b bytes.Buffer
			if err := generate(g, stepLines(acts), &b); err != nil && !strings.Contains(err.Error(), "has no adoption record") {
				t.Fatal(err)
			}
		})
	}
	// The adoption records tell where an "any" pod went in the run.
	// Without them, the generation stops at the first open choice.
	t.Run("any node", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Online = true
		if err := cfg.loadProfile("full"); err != nil {
			t.Fatal(err)
		}
		cov, _ := parseCoverage(defaultCoverage)
		o := runOpts{cfg: cfg, cov: cov, depth: 1, seed: 1, header: "test"}
		acts := []string{"settle", "create sdax-c@any#0", "settle", "create plain@vm0#0", "settle"}
		var b bytes.Buffer
		if err := generate(o, stepLines(acts), &b); err == nil || !strings.Contains(err.Error(), "step 3 settle leaves 3 outcomes of races open") {
			t.Fatalf("want a stop at step 3, got %v", err)
		}
		lines, _ := readSteps("settle\n#adopt 1\ncreate sdax-c@any#0\nsettle\n#adopt 3 alt=1\ncreate plain@vm0#0\nsettle\n#adopt 5\n")
		g, err := parseGenScript(generateScript(t, o, lines))
		if err != nil {
			t.Fatal(err)
		}
		for _, sj := range g.Expects[5].Slots {
			if sj.Slot == "sdax-c@any#0" && (sj.Node != "vm1" || len(g.Expects[5].Alts) != 0) {
				t.Fatalf("step 5: %+v, %d alternatives", sj, len(g.Expects[5].Alts))
			}
		}
		// A record that does not apply is an error in its step.
		bad, _ := readSteps("settle\n#adopt 1\ncreate sdax-c@any#0\nsettle\n#adopt 3 alt=999\n")
		if err := generate(o, bad, &b); err == nil || !strings.Contains(err.Error(), "step 3: adoption \"alt=999\": no alternative") {
			t.Fatalf("an adoption record of no alternative: %v", err)
		}
	})
}

// TestCheckCommand tests the exit codes and the output of the check
// command.
func TestCheckCommand(t *testing.T) {
	cfg := testConfig(t, "small", false)
	s := steps(t, newState(cfg), "create lnuma@vm0#0", "create sdax-c@vm0#0", "settle")
	dir := t.TempDir()
	write := func(name string, v any) string {
		p := filepath.Join(dir, name)
		var data []byte
		switch x := v.(type) {
		case string:
			data = []byte(x)
		default:
			data, _ = json.Marshal(x)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	exp := write("exp.json", s.expect(3, "settle"))
	sm := newSim(cfg, 1)
	sm.truth = sm.resolve(s)
	good := sm.observe(3, 1)
	okFile := write("ok.json", good)
	bad := sm.observe(3, 2)
	for j := range bad.Pods {
		bad.Pods[j].Ready = false
	}
	waitFile := write("wait.json", bad)
	worse := sm.observe(3, 3)
	worse.Pods[0].Restarts = 3
	failFile := write("fail.json", worse)
	lineFile := write("line.txt", "observe 3 "+string(mustJSON(t, good)))
	cases := []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"--step", "3", "--expect", exp, "--observed", okFile}, exitOK, "ok"},
		{[]string{"--step", "3", "--expect", exp, "--observed", lineFile}, exitOK, "ok"},
		{[]string{"--step", "3", "--expect", exp, "--observed", waitFile, "--since", fmt.Sprint(time.Now().Unix())}, exitWait, "wait pod"},
		{[]string{"--step", "3", "--expect", exp, "--observed", waitFile, "--elapsed", "200"}, exitFail, "fail settle timeout after 200s: pod"},
		{[]string{"--step", "3", "--expect", exp, "--observed", failFile}, exitFail, "fail pod"},
		{[]string{"--step", "4", "--expect", exp, "--observed", okFile}, exitFail, "fail check: the expectation is of step 3"},
		// A stale observation comes from an earlier step. It can be JSON
		// or a line.
		{[]string{"--step", "3", "--expect", exp, "--observed", write("stale.json", sm.observe(2, 1))}, exitFail, "fail check: " + dir + "/stale.json is the observation of step 2"},
		{[]string{"--step", "3", "--expect", exp, "--observed", write("stale.txt", "observe 2 "+string(mustJSON(t, good)))}, exitFail, "fail check: " + dir + "/stale.txt: observe line of step 2"},
		// A done observation and an empty one are not settle observations.
		{[]string{"--step", "3", "--expect", exp, "--observed", write("done-of-settle.txt", "done 3 0 {}")}, exitFail, "fail step 3 settle: want a settle observation"},
		{[]string{"--step", "3", "--expect", exp, "--observed", write("empty.json", "{}")}, exitFail, "fail step 3 settle: want a settle observation"},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		if code := runCheck(c.args, &out, &errb); code != c.code || !strings.HasPrefix(out.String(), c.out) {
			t.Fatalf("check %v: exit %d %q, want %d %q (stderr %s)", c.args, code, out.String(), c.code, c.out, errb.String())
		}
	}
	// a done observation
	a := mustAct(t, cfg, "read sdax-c@vm0#0")
	dexp := write("dexp.json", expectDone(s, s.next(a), a, 4))
	var out bytes.Buffer
	if code := runCheck([]string{"--expect", dexp, "--observed", write("done.txt", `done 4 0 {"text":"anything"}`)}, &out, &bytes.Buffer{}); code != exitOK {
		t.Fatalf("done check: %d %s", code, out.String())
	}
	out.Reset()
	if code := runCheck([]string{"--expect", dexp, "--observed", write("done-stale.txt", `done 3 0 {"text":"anything"}`)}, &out, &bytes.Buffer{}); code != exitFail || !strings.Contains(out.String(), "of step 3, the expectation is of step 4") {
		t.Fatalf("done check of a stale line: %d %s", code, out.String())
	}
	out.Reset()
	if code := runCheck([]string{"--expect", dexp, "--observed", write("done2.txt", `{"status":1}`)}, &out, &bytes.Buffer{}); code != exitFail {
		t.Fatalf("done check: %d %s", code, out.String())
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	js, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

func TestMainCommands(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"generate", "--profile", "tiny", "--steps", "10", "--seed", "3", "--depth", "1"}, nil, &out, &errb); code != 0 {
		t.Fatalf("generate: %d %s", code, errb.String())
	}
	if _, err := parseGenScript(out.String()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"bogus"}, {"generate", "--profile", "nope", "--steps", "3"}, {"generate", "--steps", "3", "--avoid", "frob"},
		{"generate", "--steps", "3", "--coverage", "C9"}, {"generate"}} {
		if code := run(args, nil, &bytes.Buffer{}, &bytes.Buffer{}); code == 0 {
			t.Fatalf("%v: exit 0", args)
		}
	}
}

func TestCoverageParse(t *testing.T) {
	for in, want := range map[string]string{"C1,C2": "C1,C2", "c1x3, C2X2,C3": "C1x3,C2x2,C3", "all": "C1,C2,C3,C4", "C4x1": "C4"} {
		c, err := parseCoverage(in)
		if err != nil || c.String() != want {
			t.Fatalf("%q: %v %v, want %s", in, c, err, want)
		}
	}
	for _, bad := range []string{"", "C5", "C1x0", "C1xx", "C2x101"} {
		if _, err := parseCoverage(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
