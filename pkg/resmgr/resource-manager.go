// Copyright 2019 Intel Corporation. All Rights Reserved.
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

package resmgr

import (
	"fmt"
	"sync"

	//	"time"

	"github.com/containers/nri-plugins/pkg/agent"
	"github.com/containers/nri-plugins/pkg/healthz"
	"github.com/containers/nri-plugins/pkg/instrumentation"
	"github.com/containers/nri-plugins/pkg/instrumentation/coverage"
	logger "github.com/containers/nri-plugins/pkg/log"
	"github.com/containers/nri-plugins/pkg/pidfile"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/control"
	"github.com/containers/nri-plugins/pkg/resmgr/dra"
	"github.com/containers/nri-plugins/pkg/resmgr/policy"
	"github.com/containers/nri-plugins/pkg/sysfs"
	"github.com/containers/nri-plugins/pkg/topology"
	"github.com/containers/nri-plugins/pkg/utils"
	"sigs.k8s.io/yaml"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1"
	"github.com/containers/nri-plugins/pkg/irq"
)

// ResourceManager is the interface we expose for controlling the CRI resource manager.
type ResourceManager interface {
	// Start starts the resource manager.
	Start() error
	// Stop stops the resource manager.
	Stop()
	// RequestShutdown asks the resource manager to shut down gracefully.
	RequestShutdown(reason string)
}

type Config = cfgapi.CommonConfig

// resmgr is the implementation of ResourceManager.
type resmgr struct {
	sync.RWMutex
	agent   *agent.Agent
	cfg     cfgapi.ResmgrConfig
	cache   cache.Cache     // cached state
	policy  policy.Policy   // resource manager policy
	control control.Control // policy controllers/enforcement
	nri     *nriPlugin      // NRI plugins, if we're running as such
	rdt     *rdtControl     // control for RDT allocation and monitoring
	blkio   *blkioControl   // control for block I/O prioritization and throttling
	dra     *dra.Plugin     // DRA kubelet plugin, if DRA is enabled
	running bool
}

const (
	topologyLogger = "topology-hints"
)

var (
	log = logger.Get("resource-manager")
)

// NewResourceManager creates a new ResourceManager instance.
func NewResourceManager(backend policy.Backend, agt *agent.Agent) (ResourceManager, error) {
	topology.SetLogger(logger.Get(topologyLogger))

	if opt.HostRoot != "" {
		sysfs.SetSysRoot(opt.HostRoot)
		topology.SetSysRoot(opt.HostRoot)
		irq.SetProcRoot(opt.HostRoot)
	}
	pidfile.SetPath(opt.PidFile)

	m := &resmgr{
		agent: agt,
	}

	if err := m.setupCache(); err != nil {
		return nil, err
	}

	log.Infof("running as an NRI plugin...")
	nrip, err := newNRIPlugin(m)
	if err != nil {
		return nil, err
	}
	m.nri = nrip

	if err := m.setupPolicy(backend); err != nil {
		return nil, err
	}

	m.rdt = newRdtControl(m, opt.HostRoot)
	m.blkio = newBlockioControl(m, opt.HostRoot)

	if err := m.setupControllers(); err != nil {
		return nil, err
	}

	m.setupHealthCheck()
	m.setupCoverage()

	return m, nil
}

// Start the resource manager.
func (m *resmgr) Start() error {
	log.Infof("starting agent, waiting for initial configuration...")
	err := m.agent.Start(m.updateConfig)
	if err != nil {
		return err
	}
	return nil
}

func (m *resmgr) updateConfig(newCfg any) (bool, error) {
	if newCfg == nil {
		return false, fmt.Errorf("can't run without effective configuration")
	}

	cfg, ok := newCfg.(cfgapi.ResmgrConfig)
	if !ok {
		if !m.running {
			return true, fmt.Errorf("got initial configuration of unexpected type %T", newCfg)
		} else {
			return false, fmt.Errorf("got configuration of unexpected type %T", newCfg)
		}
	}

	meta := cfg.GetObjectMeta()
	dump, _ := yaml.Marshal(cfg)

	if !m.running {
		log.Infof("acquired initial configuration %s (generation %d):",
			meta.GetName(), meta.GetGeneration())
		log.InfoBlock("  <initial config> ", "%s", dump)

		if err := m.start(cfg); err != nil {
			return true, fmt.Errorf("failed to start with initial configuration: %v", err)
		}

		m.running = true
		return false, nil
	}

	log.Infof("configuration update %s (generation %d):", meta.GetName(), meta.GetGeneration())
	log.InfoBlock("  <updated config> ", "%s", dump)

	reconfErr := m.reconfigure(cfg)

	// Push the updates of whichever configuration is now active, the new one or
	// the old one restored after a failure.
	if err := m.nri.pushPendingUpdates(); err != nil {
		log.Warnf("failed to apply configuration to containers: %v", err)
	}

	m.updateNodeResources()
	return false, reconfErr
}

// Start resource management once we acquired initial configuration.
func (m *resmgr) start(cfg cfgapi.ResmgrConfig) error {
	log.Infof("starting resource manager...")

	m.cfg = cfg

	mCfg := cfg.CommonConfig()
	if err := logger.Configure(&mCfg.Log); err != nil {
		log.Warnf("failed to configure logger: %v", err)
	}

	//	m.cache.ConfigureBlockIOControl(mCfg.Control.BlockIO.Enable)

	if err := instrumentation.Reconfigure(&mCfg.Instrumentation); err != nil {
		return err
	}

	if err := m.blkio.configure(&mCfg.Control.BlockIO); err != nil {
		return err
	}

	if err := m.rdt.configure(&mCfg.Control.RDT); err != nil {
		return err
	}

	// Set up DRA before starting the policy: the policy publishes its devices
	// when it starts.
	if err := m.setupDRA(&mCfg.DRA); err != nil {
		return err
	}

	if err := m.policy.Start(m.cfg.PolicyConfig()); err != nil {
		return err
	}

	if err := m.nri.start(); err != nil {
		return err
	}

	// DRA is started after NRI: a claim the kubelet sends us is allocated by the
	// policy, and the containers which have to give up resources for it are
	// updated through NRI, so there is no answering a claim before NRI is up.
	//
	// Being up is not enough, though. nri.start() returns once the runtime has
	// answered Configure, and the containers already running only reach the
	// policy with the Synchronize which follows, so the plugin refuses claims
	// until that has completed. Registering the driver here rather than there
	// keeps startup in one place and publishes our resources right away.
	if err := m.startDRA(); err != nil {
		return err
	}

	if err := m.startControllers(); err != nil {
		return err
	}

	if err := pidfile.Remove(); err != nil {
		return resmgrError("failed to remove stale/old PID file: %v", err)
	}
	if err := pidfile.Write(); err != nil {
		return resmgrError("failed to write PID file: %v", err)
	}

	log.Infof("up and running")

	return nil
}

// Stop stops the resource manager.
func (m *resmgr) Stop() {
	log.Infof("shutting down...")

	// Stop DRA before taking the lock, not after: stopping it waits for the
	// kubelet requests in flight, and such a request is holding this lock.
	m.dra.Stop()

	m.Lock()
	defer m.Unlock()

	m.nri.stop()
}

// RequestShutdown asks for a graceful shutdown, for callers which have run into
// something they cannot recover from. Stopping the agent unwinds our Start() the
// same way a SIGTERM does, which takes us through Stop() and out. Unlike Stop(),
// which tears down our own subsystems, this takes the whole process with it.
func (m *resmgr) RequestShutdown(reason string) {
	log.Infof("shutting down: %s", reason)

	m.agent.Stop()
}

// UpdateContainers pushes the pending container updates to the runtime.
func (m *resmgr) UpdateContainers() error {
	// A policy that changes containers on its own, at the end of a cold
	// start for instance, can make a refused update possible.
	m.Lock()
	m.policy.ForgetRefusedUpdates()
	m.Unlock()
	return m.nri.pushPendingUpdates()
}

// setupCache creates a cache and reloads its last saved state if found.
func (m *resmgr) setupCache() error {
	var err error

	options := cache.Options{CacheDir: opt.StateDir}
	if m.cache, err = cache.NewCache(options); err != nil {
		return resmgrError("failed to create cache: %v", err)
	}

	return nil

}

// setupPolicy sets up policy with the configured/active backend
func (m *resmgr) setupPolicy(backend policy.Backend) error {
	var err error

	// Clear the data of the previous policy. A policy resets its own data
	// on startup.
	if m.cache.GetActivePolicy() != backend.Name() {
		if err := m.cache.ResetActivePolicy(); err != nil {
			log.Warnf("failed to reset active policy: %v", err)
		}
	}

	if err := m.cache.SetActivePolicy(backend.Name()); err != nil {
		log.Warnf("failed to set active policy: %v", err)
	}

	p, err := policy.NewPolicy(backend, m.cache, &policy.Options{
		Owner: m,
	})
	if err != nil {
		return resmgrError("failed to create policy %s: %v", backend.Name(), err)
	}
	m.policy = p

	return nil
}

// setupHealthCheck prepares the resource manager for serving health-check requests.
func (m *resmgr) setupHealthCheck() {
	mux := instrumentation.HTTPServer().GetMux()
	healthz.Setup(mux)
}

// setupCoverage prepares the resource manager for serving coverage data.
func (m *resmgr) setupCoverage() {
	if !utils.TestAPIsEnabled() {
		return
	}

	mux := instrumentation.HTTPServer().GetMux()
	coverage.Setup(mux)
}

// setupControllers sets up the resource controllers.
func (m *resmgr) setupControllers() error {
	var err error

	if m.control, err = control.NewControl(m.cache); err != nil {
		return resmgrError("failed to create resource controller: %v", err)
	}

	return nil
}

// startControllers start the resource controllers.
func (m *resmgr) startControllers() error {
	cfg := m.cfg.CommonConfig()
	if err := m.control.StartStopControllers(&cfg.Control); err != nil {
		return resmgrError("failed to start resource controllers: %v", err)
	}

	return nil
}

// updateNodeResources refreshes what we export about the resources of the
// node, after anything which may have changed the policy's allocations.
func (m *resmgr) updateNodeResources() {
	m.updateTopologyZones()
	m.updateNodeExtendedResources()
}

// updateTopologyZones updates the 'topology zone' CRDs.
func (m *resmgr) updateTopologyZones() {
	if zones := m.policy.GetTopologyZones(); len(zones) != 0 {
		log.Infof("updating topology zones...")
		if err := m.agent.UpdateNrtCR(m.policy.ActivePolicy(), zones); err != nil {
			log.Errorf("failed to update topology zones: %v", err)
		}
	}
}

// updateNodeExtendedResources reconciles the node-level extended
// resources the active policy manages.
func (m *resmgr) updateNodeExtendedResources() {
	resources := m.policy.GetExtendedResources()
	if err := m.agent.UpdateNodeExtendedResources(resources); err != nil {
		log.Errorf("failed to update node extended resources: %v", err)
	}
}

func (m *resmgr) reconfigure(cfg cfgapi.ResmgrConfig) error {
	apply := func(cfg cfgapi.ResmgrConfig) error {
		mCfg := cfg.CommonConfig()

		if err := m.reconfigureDRA(&mCfg.DRA); err != nil {
			return err
		}

		if err := logger.Configure(&mCfg.Log); err != nil {
			log.Warnf("failed to configure logger: %v", err)
		}
		if err := instrumentation.Reconfigure(&mCfg.Instrumentation); err != nil {
			return err
		}
		if err := m.control.StartStopControllers(&mCfg.Control); err != nil {
			log.Warnf("failed to restart controllers: %v", err)
		}

		//  m.cache.ConfigureBlockIOControl(mCfg.Control.BlockIO.Enable)

		if err := m.blkio.configure(&mCfg.Control.BlockIO); err != nil {
			return err
		}

		if err := m.rdt.configure(&mCfg.Control.RDT); err != nil {
			return err
		}

		return m.policy.Reconfigure(cfg.PolicyConfig())
	}

	m.Lock()
	defer m.Unlock()

	log.Infof("activating new configuration...")
	err := apply(cfg)
	if err == nil {
		m.cfg = cfg
		return nil
	}

	log.Errorf("failed to apply update: %v", err)

	revertErr := apply(m.cfg)
	if revertErr != nil {
		log.Warnf("failed to revert configuration: %v", revertErr)
	}

	return err
}
