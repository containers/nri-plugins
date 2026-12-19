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

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
)

// hostMap maps the Nodes of this cluster to the pool hosts (qemu VMs).
type hostMap struct {
	nodeHost  map[string]api.Host // node name -> host
	hostNode  map[string]string   // host name -> node name
	hostnames map[string]string   // node name -> kubernetes.io/hostname label
	// unlabeled lists the nodes that have a host but no hostname label.
	unlabeled []string
}

// mapHosts returns the map of the nodes to their hosts. The host of a node
// is the host whose uuid equals the node's systemUUID (lower case, without
// dashes), or else the host whose name is the node name. A host maps to at
// most one node. A node without a host is not a pool host. A node without
// a kubernetes.io/hostname label is not a pool host either, because the
// pool's node selector selects nodes by that label.
func mapHosts(hosts []api.Host, nodes []*corev1.Node) hostMap {
	hm := hostMap{nodeHost: map[string]api.Host{}, hostNode: map[string]string{}, hostnames: map[string]string{}}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	// Match all uuids before any name, so a node that has the name of
	// another node's host cannot take that host.
	claimed := map[string]*corev1.Node{} // host name -> node
	found := map[string]*api.Host{}      // node name -> host
	claim := func(n *corev1.Node, h *api.Host) {
		claimed[h.Name] = n
		found[n.Name] = h
	}
	for _, n := range nodes {
		uuid := api.NormUUID(n.Status.NodeInfo.SystemUUID)
		if uuid == "" {
			continue
		}
		for i := range hosts {
			if _, taken := claimed[hosts[i].Name]; !taken && api.NormUUID(hosts[i].UUID) == uuid {
				claim(n, &hosts[i])
				break
			}
		}
	}
	for _, n := range nodes {
		if found[n.Name] != nil {
			continue
		}
		for i := range hosts {
			if _, taken := claimed[hosts[i].Name]; !taken && hosts[i].Name == n.Name {
				claim(n, &hosts[i])
				break
			}
		}
	}
	for _, n := range nodes {
		h := found[n.Name]
		if h == nil {
			continue
		}
		v := n.Labels[corev1.LabelHostname]
		if v == "" {
			hm.unlabeled = append(hm.unlabeled, n.Name)
			continue
		}
		hm.nodeHost[n.Name] = *h
		hm.hostNode[h.Name] = n.Name
		hm.hostnames[n.Name] = v
	}
	return hm
}

// mapNodes returns the map of the cluster's Nodes to the server's hosts
// and logs the map when it changes.
func (c *Controller) mapNodes(ctx context.Context) (hostMap, error) {
	cctx, cancel := c.callContext(ctx)
	defer cancel()
	hosts, err := c.pool.Hosts(cctx)
	if err != nil {
		return hostMap{}, fmt.Errorf("list hosts: %w", err)
	}
	nodes, err := c.nodes.List(labels.Everything())
	if err != nil {
		return hostMap{}, err
	}
	hm := mapHosts(hosts, nodes)
	for _, n := range hm.unlabeled {
		if !c.noLabel[n] {
			c.noLabel[n] = true
			c.logf("node %s has no %s label: not a pool host", n, corev1.LabelHostname)
		}
	}
	if s := hm.String(); s != c.hostMapStr {
		c.logf("pool hosts of nodes: %s", s)
		c.hostMapStr = s
	}
	return hm, nil
}

// String returns the node=host pairs, sorted by node name.
func (hm hostMap) String() string {
	ns := make([]string, 0, len(hm.nodeHost))
	for n, h := range hm.nodeHost {
		ns = append(ns, n+"="+h.Name)
	}
	sort.Strings(ns)
	return "[" + strings.Join(ns, " ") + "]"
}
