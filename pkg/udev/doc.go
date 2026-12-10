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

// Package udev reads kernel uevents from the uevent netlink socket.
//
// When the kernel creates a network device, it can send several uevents
// per CPU at once. The readers of this package handle such floods as
// follows:
//   - A Reader requests a large socket receive buffer, where the kernel
//     queues the events until they are read. It reads one event at a time,
//     and ignores the messages that other processes sent.
//   - An EventReader parses each event separately, so it only skips a
//     malformed event.
//   - A Monitor filters the events in its reading goroutine, so it drops
//     unwanted events as soon as it reads them. It never drops a wanted
//     event itself. While the receiver is slow, the events wait in the
//     kernel queue.
//   - After a loss, the EventReader returns a loss event (Event.Lost) when
//     the kernel queue is empty again. The receiver should then re-read
//     the state that it follows.
package udev

// Notes:
//     The implementation of Reader was inspired a lot by the existing
//     but mostly unmaintained github.com/s-urbaniak/uevent golang package.

//
// Examples:
//
// Reading udev events using udev.EventReader:
//
//    package main
//
//    import (
//    	"github.com/containers/nri-plugins/pkg/udev"
//    	"sigs.k8s.io/yaml"
//
//    	logger "github.com/containers/nri-plugins/pkg/log"
//    )
//
//    var (
//    	log = logger.Get("udev")
//    )
//
//    func main() {
//    	r, err := udev.NewEventReader()
//    	if err != nil {
//    		log.Fatalf("failed to create udev event reader: %v", err)
//    	}
//
//    	events := make(chan *udev.Event, 64)
//
//    	go func() {
//    		for evt := range events {
//    			dump(evt)
//    		}
//    	}()
//
//    	for {
//    		e, err := r.Read()
//    		if err != nil {
//    			log.Fatalf("failed to read udev event: %v", err)
//    		}
//    		events <- e
//    	}
//    }
//
//    func dump(e *udev.Event) {
//    	dump, err := yaml.Marshal(e)
//    	if err != nil {
//    		log.Errorf("failed to marshal event: %v\n", err)
//    		return
//    	}
//    	log.InfoBlock("udev reader ", "%s", dump)
//    }
//
// Filtered reading of udev events using udev.Monitor:
//
//    package main
//
//    import (
//    	"os"
//    	"strings"
//
//    	"github.com/containers/nri-plugins/pkg/udev"
//    	"sigs.k8s.io/yaml"
//
//    	logger "github.com/containers/nri-plugins/pkg/log"
//    )
//
//    var (
//    	log = logger.Get("udev")
//    )
//
//    func main() {
//    	var (
//    		filters = parseFilters()
//    		events  = make(chan *udev.Event, 64)
//    	)
//
//    	m, err := udev.NewMonitor(udev.WithFilters(filters...))
//    	if err != nil {
//    		log.Fatalf("failed to create udev event reader: %v", err)
//    	}
//
//    	m.Start(events)
//
//    	for evt := range events {
//    		if evt.Lost {
//    			log.Warnf("lost events")
//    			continue
//    		}
//    		dump(evt)
//    	}
//    }
//
//    func parseFilters() []map[string]string {
//    	var filters []map[string]string
//
//    	for _, arg := range os.Args[1:] {
//    		if !strings.Contains(arg, "=") {
//    			continue
//    		}
//
//    		filter := map[string]string{}
//    		for _, expr := range strings.Split(arg, ",") {
//    			kv := strings.SplitN(expr, "=", 2)
//    			if len(kv) != 2 {
//    				log.Fatalf("invalid filter expression %s (in %s)", expr, arg)
//    			}
//    			filter[strings.ToUpper(kv[0])] = kv[1]
//    		}
//    		if len(filter) > 0 {
//    			log.Infof("using parsed filter: %v", filter)
//    			filters = append(filters, filter)
//    		}
//    	}
//
//    	return filters
//    }
//
//    func dump(e *udev.Event) {
//    	dump, err := yaml.Marshal(e)
//    	if err != nil {
//    		log.Errorf("failed to marshal event: %v\n", err)
//    		return
//    	}
//    	log.InfoBlock("monitor ", "%s", dump)
//    }
//
