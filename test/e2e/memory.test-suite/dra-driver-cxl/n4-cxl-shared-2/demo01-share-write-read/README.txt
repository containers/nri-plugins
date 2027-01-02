CXL memory sharing: the live demo
=================================
The guide for the demo is docs/memory/cxl/demo.md in the nri-plugins tree.
It describes the stories (local, pool, pool-shared-fs, pool-fs, the wizard
and llm-share), how to prepare a host, the presenter's screen, every step
with what to point at, the latency variant, the results and
troubleshooting.

This directory is not a test. Its setup and teardown run as the tests
test98-demo-setup and test99-demo-teardown of n4-cxl-shared-2, and a run
of the suite skips them. bin/demo is the entry point. It finds the tree
from the nearest directory above it that has the go.mod of
github.com/containers/nri-plugins, or from NRI_PLUGINS_SRC.

  bin/demo setup local      set up a story (local, pool, pool-shared-fs,
                            pool-fs [ext4|xfs|btrfs], wizard, llm-share)
  bin/demo local            run its steps in the presenter's terminal
  bin/demo commands         the commands of the six terminals
  bin/demo teardown         leave all VMs clean
  bin/demo selftest         the desk check: it renders every view from
                            testdata/ and runs the wizard's checks and the
                            host scripts against stubs. It needs no VM.

bin/ has the scripts, bin/tools/ has the tools that run in the pods,
manifests/ has the pods and claims of the stories, image/ has the demo
image and testdata/ has the samples of the selftest. A demo writes its
state to run/ and its captures to captures/, and git ignores both.
