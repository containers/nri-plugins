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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// eventsScript prints what warning_events of the observer in argv[1]
// returns for the Warning events of a refused pod u1 and a pod u2 with
// many messages. The pod u1 has one old refusal and six newer events,
// which repeat three messages, as after kubelet restarts. Kubelet sends
// no new refusal event while its spam filter holds it back (A12).
const eventsScript = `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("mbt_observe", sys.argv[1])
obs = importlib.util.module_from_spec(spec)
spec.loader.exec_module(obs)
def ev(uid, t, msg, kind="Pod"):
    return {"involvedObject": {"kind": kind, "uid": uid}, "reason": "FailedPrepareDynamicResources",
            "message": msg, "lastTimestamp": "2026-12-21T10:%s:00Z" % t}
items = [ev("u1", "00", "no fsdax namespace"), ev("u1", "01", "hole"), ev("u1", "02", "not registered"),
         ev("u1", "03", "EOF"), ev("u1", "04", "hole"), ev("u1", "05", "EOF"), ev("u1", "06", "hole"),
         ev("u1", "07", "claim event", kind="ResourceClaim")]
items += [ev("u2", "%02d" % m, "m%02d" % m) for m in range(30)]
out = obs.warning_events(items)
print(json.dumps({uid: [e["message"] for e in evs] for uid, evs in out.items()}))
`

// TestObserverKeepsDistinctEvents checks that the observer keeps the
// newest event of each message of a pod, newest first, at most 20. So the
// refusal of a Prepare stays in "events" when newer events repeat other
// messages (A12).
func TestObserverKeepsDistinctEvents(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	observer := filepath.Join("testdata", "mbt-observe.py")
	// Go test caches a result only over the files of the module that the
	// test opens.
	if _, err := os.ReadFile(observer); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python, "-I", "-B", "-c", eventsScript, observer).CombinedOutput()
	if err != nil {
		t.Fatalf("warning_events: %v\n%s", err, out)
	}
	var got map[string][]string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("warning_events: %v\n%s", err, out)
	}
	if want := []string{"hole", "EOF", "not registered", "no fsdax namespace"}; !reflect.DeepEqual(got["u1"], want) {
		t.Errorf("events of u1 %q, want %q", got["u1"], want)
	}
	var want []string
	for m := 29; m >= 10; m-- {
		want = append(want, fmt.Sprintf("m%02d", m))
	}
	if !reflect.DeepEqual(got["u2"], want) {
		t.Errorf("events of u2 %q, want the 20 newest %q", got["u2"], want)
	}
}
