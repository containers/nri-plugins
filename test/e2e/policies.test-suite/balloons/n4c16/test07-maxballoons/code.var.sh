cleanup-test

relaunch-policy balloons "${TEST_DIR}/balloons-maxballoons.cfg"

# pod0: try to fit in the empty singleton balloon, which can have only 2 CPUs
CPUREQ="3" CPULIM="3"
( POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: singleton" CONTCOUNT=1 wait_t=5s create balloons-busybox ) && {
    error "creating pod0 succeeded but was expected to fail with balloon allocation error"
}
vm-command "kubectl describe pod pod0"
if ! grep -q 'no suitable balloon instance available' <<< "$COMMAND_OUTPUT"; then
    error "could not find 'no suitable balloon instance available' in pod0 description"
fi
delete-pods pod0

# pod0 again: allocate 1500/2000 mCPUs of the singleton balloon
CPUREQ="1500m" CPULIM="1500m"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: singleton" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'len(cpus["pod0c0"]) == 2'

# pod1: allocate the rest 500/2000 mCPUs of the singleton balloon
CPUREQ="500m" CPULIM="500m"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: singleton" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'cpus["pod0c0"] == cpus["pod1c0"]'

# pod2: try to fit in the already full singleton balloon
CPUREQ="100m" CPULIM="100m"
( POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: singleton" CONTCOUNT=1 wait_t=5s create balloons-busybox ) && {
    error "creating pod2 succeeded but was expected to fail with balloon allocation error"
}
echo "pod2 creation failed with an error as expected"
vm-command "kubectl describe pod pod2"
if ! grep -q 'no suitable balloon instance available' <<< "$COMMAND_OUTPUT"; then
    error "could not find 'no suitable balloon instance available' in pod2 description"
fi
delete-pods pod2

# pod2: create dynamically the first dynamictwo balloon
CPUREQ="800m" CPULIM="800m"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: dynamictwo" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'len(cpus["pod2c0"]) == 1'

# pod3: create dynamically the second dynamictwo balloon
CPUREQ="600m" CPULIM="600m"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: dynamictwo" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'disjoint_sets(cpus["pod2c0"], cpus["pod3c0"])'

# pod4: preferring new balloon fails, but this fits in the second dynamictwo balloon
CPUREQ="300m" CPULIM="300m"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: dynamictwo" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'cpus["pod4c0"] == cpus["pod3c0"]'

# pod5: preferring new balloon fails, and fitting to existing dynamictwo balloons fails
CPUREQ="300m" CPULIM="300m"
( POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: dynamictwo" CONTCOUNT=1 wait_t=5s create balloons-busybox ) && {
    error "creating pod5 succeeded but was expected to fail with balloon allocation error"
}
vm-command "kubectl describe pod pod5"
if ! grep -q 'no suitable balloon instance available' <<< "$COMMAND_OUTPUT"; then
    error "could not find 'no suitable balloon instance available' in pod5 description"
fi
delete-pods pod5

# pod5 again: take 9 CPUs, and leave 2 CPUs of the node free
CPUREQ="9" CPULIM="9"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: upto10" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'len(cpus["pod5c0"]) == 9'

# pod6: the balloon of pod5 has room for only one more CPU because of
# maxCPUs, although the node has two free CPUs. So pod6 gets a new balloon.
CPUREQ="2" CPULIM="2"
POD_ANNOTATION="balloon.balloons.resource-policy.nri.io: upto10" CONTCOUNT=1 create balloons-busybox
report allowed
verify 'len(cpus["pod5c0"]) == 9' \
       'len(cpus["pod6c0"]) == 2' \
       'disjoint_sets(cpus["pod5c0"], cpus["pod6c0"])'

cleanup-test

# Try starting nri-resource-policy with a configuration where MinBalloons and
# MaxBalloons of the same balloon type contradict.
helm-terminate
helm_config=${TEST_DIR}/balloons-maxballoons-impossible.cfg expect-launch-failure balloons

helm-terminate
