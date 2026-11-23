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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestExecutorKillAtPerVM runs the driver-kill-at functions of the
// executor with stubs of the VM commands. Each VM has its own watcher
// (A31). Arming a watcher on another VM leaves the first one running, and
// a driver fault disarms only the watcher of its own VM. Arming again on a
// VM stops the earlier watcher of that VM. The teardown stops every
// watcher.
func TestExecutorKillAtPerVM(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	executor := filepath.Join("testdata", "mbt.source.sh")
	// Go test caches a result only over the files of the module that the
	// test opens.
	if _, err := os.ReadFile(executor); err != nil {
		t.Fatal(err)
	}
	script := `
source "$1" || exit 1
MBT_VMDIR=([vm0]=vm0 [vm1]=vm1 [vm2]=vm2)
calls=()
mbt-sh() {
    case "$2" in
        *"kill-at --marker"*) calls+=("arm $1");;
        *kill-at-disarm*) calls+=("disarm $1");;
        *) calls+=("sh $1");;
    esac
    MBT_OUT='{"armed": true, "pid": 1}'
}
vmdir-command-q() { calls+=("stop $1"); }
dra-py() { [ "$1" == assert ] || echo 1; }
mbt-act-driver-kill-at vm0 ns
mbt-act-driver-kill-at vm1 mount
mbt-killat-disarm vm0 driver-kill
mbt-killat-disarm vm2 driver-kill
mbt-act-driver-kill-at vm0 region
calls+=(teardown)
mbt-killat-stop
calls+=("left:${!MBT_KILLAT_VMS[*]}")
printf '%s\n' "${calls[@]}"
`
	out, err := exec.Command(bash, "-c", script, "bash", executor).CombinedOutput()
	if err != nil {
		t.Fatalf("bash: %v\n%s", err, out)
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	// The teardown stops the watchers in any order.
	if i := slices.Index(got, "teardown"); i >= 0 && i < len(got)-1 {
		sort.Strings(got[i+1 : len(got)-1])
	}
	want := []string{"arm vm0", "arm vm1", "disarm vm0", "stop vm0", "arm vm0", "teardown", "stop vm0", "stop vm1", "left:"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
