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

package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QMP is a Monitor that talks QMP over a unix socket. One connection
// demultiplexes responses (by "id") and events. The connection is opened on
// demand and kept open, so that no DEVICE_DELETED event is missed. It is
// opened again after an error.
type QMP struct {
	Path         string
	PollInterval time.Duration
	Log          Logf

	// dialSem serializes acquire, so that only one goroutine dials. A
	// command waits for it until its context ends. The dial does not hold
	// mu, because the read loop of the new connection takes mu for a
	// DEVICE_DELETED event, and such an event can come before the reply to
	// qmp_capabilities.
	dialSem chan struct{}
	mu      sync.Mutex
	closed  bool // Close is final: no redial afterwards
	conn    *qmpConn
	deleted map[string]time.Time // DEVICE_DELETED seen, by device id
	waiters map[string][]chan struct{}
}

// NewQMP returns a QMP monitor for the socket path.
func NewQMP(path string, log Logf) *QMP {
	return &QMP{
		Path:         path,
		PollInterval: 2 * time.Second,
		Log:          log,
		dialSem:      make(chan struct{}, 1),
		deleted:      map[string]time.Time{},
		waiters:      map[string][]chan struct{}{},
	}
}

type qmpMessage struct {
	QMP    json.RawMessage `json:"QMP,omitempty"`
	Return json.RawMessage `json:"return,omitempty"`
	Error  *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error,omitempty"`
	ID    json.RawMessage `json:"id,omitempty"`
	Event string          `json:"event,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

type qmpConn struct {
	c net.Conn
	// writeSem serializes the writes. A command waits for it until its
	// context ends.
	writeSem chan struct{}
	mu       sync.Mutex
	pending  map[string]chan *qmpMessage
	nextID   uint64
	greeting chan *qmpMessage
	done     chan struct{}
	err      error
}

func (c *qmpConn) readLoop(onEvent func(*qmpMessage)) {
	dec := json.NewDecoder(c.c)
	gotGreeting := false
	for {
		m := &qmpMessage{}
		if err := dec.Decode(m); err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			close(c.done)
			return
		}
		switch {
		case m.QMP != nil && !gotGreeting:
			gotGreeting = true
			c.greeting <- m
		case m.Event != "":
			onEvent(m)
		case m.ID != nil:
			var id string
			if err := json.Unmarshal(m.ID, &id); err != nil {
				id = string(m.ID)
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
}

func (c *qmpConn) execute(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := "fcp-" + strconv.FormatUint(c.nextID, 10)
	ch := make(chan *qmpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	req := map[string]any{"execute": cmd, "id": id}
	if args != nil {
		req["arguments"] = args
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := c.write(ctx, append(b, '\n')); err != nil {
		return nil, fmt.Errorf("qmp write: %w", err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, &Error{Class: m.Error.Class, Desc: m.Error.Desc, Command: cmd}
		}
		return m.Return, nil
	case <-c.done:
		return nil, fmt.Errorf("qmp connection closed: %v", c.err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// write sends a request. It returns an error if ctx ends before the whole
// request is sent, and it sends nothing if ctx has ended already. If it sent
// nothing, the error is a *NotSentError. If only a part of the request is
// sent, it closes the connection, because qemu would read the next request as
// the rest of it.
func (c *qmpConn) write(ctx context.Context, b []byte) error {
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return &NotSentError{fmt.Errorf("waiting for the write of another command: %w", ctx.Err())}
	}
	defer func() { <-c.writeSem }()
	// The select can take the semaphore although ctx has ended.
	if err := ctx.Err(); err != nil {
		return &NotSentError{err}
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.c.SetWriteDeadline(time.Unix(1, 0))
		close(stopped)
	})
	n, err := c.c.Write(b)
	if !stop() {
		// The deadline must not end the next write.
		<-stopped
		_ = c.c.SetWriteDeadline(time.Time{})
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if n == 0 {
		return &NotSentError{err}
	}
	_ = c.c.Close()
	<-c.done // so that the next command connects again
	return err
}

func (q *QMP) dial(ctx context.Context) (*qmpConn, error) {
	nc, err := dialUnix(ctx, q.Path)
	if err != nil {
		return nil, fmt.Errorf("qmp connect %s: %w", q.Path, err)
	}
	c := &qmpConn{
		c:        nc,
		writeSem: make(chan struct{}, 1),
		pending:  map[string]chan *qmpMessage{},
		greeting: make(chan *qmpMessage, 1),
		done:     make(chan struct{}),
	}
	go c.readLoop(q.onEvent)
	select {
	case <-c.greeting:
	case <-c.done:
		_ = nc.Close()
		return nil, fmt.Errorf("qmp %s: no greeting: %v", q.Path, c.err)
	case <-ctx.Done():
		_ = nc.Close()
		return nil, fmt.Errorf("qmp %s: no greeting: %w (is another client connected?)", q.Path, ctx.Err())
	}
	if _, err := c.execute(ctx, "qmp_capabilities", nil); err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("qmp %s: capabilities negotiation: %w", q.Path, err)
	}
	return c, nil
}

func (q *QMP) onEvent(m *qmpMessage) {
	var data struct {
		Device string `json:"device"`
		Path   string `json:"path"`
	}
	_ = json.Unmarshal(m.Data, &data)
	q.Log.printf("qmp %s: event %s %s", q.Path, m.Event, string(m.Data))
	id := data.Device
	if id == "" {
		id = strings.TrimPrefix(data.Path, "/machine/peripheral/")
	}
	if m.Event != "DEVICE_DELETED" {
		return
	}
	q.mu.Lock()
	q.deleted[id] = time.Now()
	ws := q.waiters[id]
	delete(q.waiters, id)
	q.mu.Unlock()
	for _, w := range ws {
		close(w)
	}
}

// acquire returns the connection, which it opens if there is none.
func (q *QMP) acquire(ctx context.Context) (*qmpConn, error) {
	select {
	case q.dialSem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("qmp %s: waiting for the dial of another command: %w", q.Path, ctx.Err())
	}
	defer func() { <-q.dialSem }()
	q.mu.Lock()
	if q.conn != nil {
		select {
		case <-q.conn.done:
			_ = q.conn.c.Close()
			q.conn = nil
		default:
		}
	}
	c, closed := q.conn, q.closed
	q.mu.Unlock()
	switch {
	case closed:
		return nil, ErrClosed
	case c != nil:
		return c, nil
	}
	c, err := q.dial(ctx)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		// Close ran during the dial, and a closed monitor keeps no connection.
		_ = c.c.Close()
		return nil, ErrClosed
	}
	q.conn = c
	return c, nil
}

// Execute runs a QMP command and unmarshals its return value into result
// (unless result is nil). A command that it did not send makes it return a
// *NotSentError.
func (q *QMP) Execute(ctx context.Context, cmd string, args any, result any) error {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()
	c, err := q.acquire(ctx)
	if err != nil {
		return &NotSentError{err}
	}
	ret, err := c.execute(ctx, cmd, args)
	if cmd != "human-monitor-command" && !strings.HasPrefix(cmd, "qom-") && !strings.HasPrefix(cmd, "query-") {
		a, _ := json.Marshal(args)
		if err != nil {
			q.Log.printf("qmp %s: %s %s: error: %v", q.Path, cmd, a, err)
		} else {
			q.Log.printf("qmp %s: %s %s: %s", q.Path, cmd, a, string(ret))
		}
	}
	if err != nil {
		return err
	}
	if result != nil && len(ret) > 0 {
		return json.Unmarshal(ret, result)
	}
	return nil
}

// HumanMonitorCommand runs an HMP command over QMP.
func (q *QMP) HumanMonitorCommand(ctx context.Context, line string) (string, error) {
	var out string
	if err := q.Execute(ctx, "human-monitor-command", map[string]any{"command-line": line}, &out); err != nil {
		return "", err
	}
	out = strings.ReplaceAll(out, "\r", "")
	return out, hmpError(out, line)
}

// Version implements Monitor.
func (q *QMP) Version(ctx context.Context) (string, error) {
	var v struct {
		Qemu struct {
			Major, Minor, Micro int
		} `json:"qemu"`
		Package string `json:"package"`
	}
	if err := q.Execute(ctx, "query-version", nil, &v); err != nil {
		return "", err
	}
	return NormalizeVersion(fmt.Sprintf("%d.%d.%d %s", v.Qemu.Major, v.Qemu.Minor, v.Qemu.Micro, v.Package)), nil
}

// QMPObjectAddArgs returns the arguments of QMP object-add for the backend.
func QMPObjectAddArgs(b MemoryBackend) map[string]any {
	args := map[string]any{"qom-type": b.QomType, "id": b.ID, "size": b.Size}
	if b.Share {
		args["share"] = true
	}
	if b.QomType == MemoryBackendFile {
		args["mem-path"] = b.MemPath
		if b.Align != 0 {
			args["align"] = b.Align
		}
	}
	return args
}

// QMPDeviceAddArgs returns the arguments of QMP device_add for the device.
// The sn property is a uint64 qdev property: QMP wants a JSON number.
func QMPDeviceAddArgs(d CXLType3) map[string]any {
	args := map[string]any{
		"driver": "cxl-type3",
		"bus":    d.Bus,
		"id":     d.ID,
		"sn":     d.Serial,
	}
	if d.VolatileMemdev != "" {
		args["volatile-memdev"] = d.VolatileMemdev
	}
	if d.PersistentMemdev != "" {
		args["persistent-memdev"] = d.PersistentMemdev
	}
	if d.LSA != "" {
		args["lsa"] = d.LSA
	}
	return args
}

// ObjectAdd implements Monitor.
func (q *QMP) ObjectAdd(ctx context.Context, b MemoryBackend) error {
	return q.Execute(ctx, "object-add", QMPObjectAddArgs(b), nil)
}

// ObjectDel implements Monitor.
func (q *QMP) ObjectDel(ctx context.Context, id string) error {
	return q.Execute(ctx, "object-del", map[string]any{"id": id}, nil)
}

// DeviceAdd implements Monitor.
func (q *QMP) DeviceAdd(ctx context.Context, d CXLType3) error {
	q.mu.Lock()
	delete(q.deleted, d.ID)
	q.mu.Unlock()
	return q.Execute(ctx, "device_add", QMPDeviceAddArgs(d), nil)
}

// DeviceDel implements Monitor.
func (q *QMP) DeviceDel(ctx context.Context, id string) error {
	return q.Execute(ctx, "device_del", map[string]any{"id": id}, nil)
}

// QueryMemdevs implements Monitor.
func (q *QMP) QueryMemdevs(ctx context.Context) ([]Memdev, error) {
	var mds []Memdev
	if err := q.Execute(ctx, "query-memdev", nil, &mds); err != nil {
		return nil, err
	}
	return mds, nil
}

// QueryTree implements Monitor. It reads the CXL topology from QOM.
func (q *QMP) QueryTree(ctx context.Context) (*Tree, error) {
	return q.queryTreeQOM(ctx)
}

// QomGet implements Monitor.
func (q *QMP) QomGet(ctx context.Context, path, property string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := q.qomGet(ctx, path, property, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// qomGet unmarshals the value of a QOM property into v.
func (q *QMP) qomGet(ctx context.Context, path, property string, v any) error {
	return q.Execute(ctx, "qom-get", map[string]any{"path": path, "property": property}, v)
}

type qomItem struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

var cxlDrivers = map[string]bool{"pxb-cxl": true, "cxl-rp": true, "cxl-upstream": true, "cxl-downstream": true, "cxl-type3": true}

// queryTreeQOM builds the Tree from qom-list of /machine/peripheral,
// /machine/peripheral-anon and the buses of the ports, and from the
// parent_bus, sn, volatile-memdev, persistent-memdev, lsa and numa_node
// properties. The bus that a port provides has the port's id, and the bus of
// a pxb-cxl has the pxb-cxl's id. A failed read fails the query, because a
// tree without the backend of a device would show the device as a device of
// nobody. A device that is unplugged during the query is not in the tree.
func (q *QMP) queryTreeQOM(ctx context.Context) (*Tree, error) {
	driver := map[string]string{} // device path -> driver
	for _, dir := range []string{"/machine/peripheral", "/machine/peripheral-anon"} {
		var items []qomItem
		if err := q.Execute(ctx, "qom-list", map[string]any{"path": dir}, &items); err != nil {
			if dir == "/machine/peripheral" || !IsNotFound(err) {
				return nil, err
			}
			continue
		}
		for _, it := range items {
			if drv, ok := strings.CutPrefix(it.Type, "child<"); ok && cxlDrivers[strings.TrimSuffix(drv, ">")] {
				driver[dir+"/"+it.Name] = strings.TrimSuffix(drv, ">")
			}
		}
	}
	id := func(path string) string {
		if strings.HasPrefix(path, "/machine/peripheral/") {
			return strings.TrimPrefix(path, "/machine/peripheral/")
		}
		return ""
	}
	parent := map[string]string{} // device id or path -> parent bus name
	paths := make([]string, 0, len(driver))
	for p := range driver {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	t := &Tree{}
	for _, p := range paths {
		if driver[p] == "pxb-cxl" {
			n := -1
			if err := q.qomGetOptional(ctx, p, "numa_node", &n); err != nil {
				return nil, err
			}
			t.HostBridges = append(t.HostBridges, TreeHostBridge{ID: id(p), NUMANode: numaOrUnknown(n)})
			continue
		}
		var pb string
		err := q.qomGet(ctx, p, "parent_bus", &pb)
		bus := pb[strings.LastIndex(pb, "/")+1:]
		d := Type3Device{ID: id(p), Bus: bus}
		if err == nil && driver[p] == "cxl-type3" {
			err = q.readType3(ctx, p, &d)
		}
		if isDeviceNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		parent[p] = bus
		if driver[p] == "cxl-type3" {
			t.Type3 = append(t.Type3, d)
		}
	}
	isHB := map[string]bool{}
	for _, hb := range t.HostBridges {
		isHB[hb.ID] = true
	}
	hostBridge := func(p string) string {
		bus := parent[p]
		for i := 0; i < 16 && bus != ""; i++ {
			if isHB[bus] {
				return bus
			}
			bus = parent["/machine/peripheral/"+bus]
		}
		return ""
	}
	for _, p := range paths {
		drv := driver[p]
		if drv != "cxl-downstream" && drv != "cxl-rp" {
			continue
		}
		port := Port{Bus: id(p), Kind: PortDownstream, HostBridge: hostBridge(p)}
		if drv == "cxl-rp" {
			port.Kind = PortRootPort
		}
		if port.Bus == "" || port.HostBridge == "" {
			continue
		}
		for _, c := range paths {
			if parent[c] == port.Bus && driver[c] != "pxb-cxl" {
				port.Children = append(port.Children, TreeDevice{Driver: driver[c], ID: id(c)})
			}
		}
		// A device that is not a CXL device also takes the port. Only the
		// bus of the port lists it, as a link child[N] to the device.
		var items []qomItem
		err := q.Execute(ctx, "qom-list", map[string]any{"path": p + "/" + port.Bus}, &items)
		if err != nil && !IsNotFound(err) {
			return nil, err
		}
		for _, it := range items {
			drv, ok := strings.CutPrefix(it.Type, "link<")
			drv = strings.TrimSuffix(drv, ">")
			if ok && strings.HasPrefix(it.Name, "child[") && !cxlDrivers[drv] {
				port.Children = append(port.Children, TreeDevice{Driver: drv})
			}
		}
		t.Ports = append(t.Ports, port)
	}
	return t, nil
}

// readType3 reads the serial and the backends of a cxl-type3 device into d.
func (q *QMP) readType3(ctx context.Context, path string, d *Type3Device) error {
	var sn *uint64
	if err := q.qomGetOptional(ctx, path, "sn", &sn); err != nil {
		return err
	}
	if sn != nil {
		d.Serial, d.HasSerial = *sn, true
	}
	for prop, id := range map[string]*string{
		"volatile-memdev": &d.VolatileMemdev, "persistent-memdev": &d.PersistentMemdev, "lsa": &d.LSA,
	} {
		// a link that is not set reads as ""
		if err := q.qomGetOptional(ctx, path, prop, id); err != nil {
			return err
		}
		*id = strings.TrimPrefix(*id, "/objects/")
	}
	return nil
}

// qomGetOptional is qomGet for a property that some qemu versions do not
// have. It leaves v as it is if the device does not have the property.
func (q *QMP) qomGetOptional(ctx context.Context, path, property string, v any) error {
	err := q.qomGet(ctx, path, property, v)
	if IsNotFound(err) && !isDeviceNotFound(err) {
		return nil
	}
	return err
}

// DeviceExists returns true if /machine/peripheral/<id> exists. It returns
// false without a query if a DEVICE_DELETED event for the id has arrived.
func (q *QMP) DeviceExists(ctx context.Context, id string) (bool, error) {
	q.mu.Lock()
	_, deleted := q.deleted[id]
	q.mu.Unlock()
	if deleted {
		return false, nil
	}
	var typ string
	err := q.qomGet(ctx, "/machine/peripheral/"+id, "type", &typ)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// BackendMapped implements Monitor.
func (q *QMP) BackendMapped(ctx context.Context, objID string) (bool, error) {
	out, err := q.HumanMonitorCommand(ctx, "info mtree")
	if err != nil {
		return false, err
	}
	return BackendMappedIn(out, objID), nil
}

// WaitDeviceDeleted implements Monitor. It returns when DEVICE_DELETED for
// the device arrives, or when a check that runs every PollInterval finds
// the device gone.
func (q *QMP) WaitDeviceDeleted(ctx context.Context, id string) error {
	_, err := q.acquire(ctx)
	if errors.Is(err, ErrClosed) {
		return err
	}
	if err != nil {
		// The connection cannot deliver events, so poll.
		return pollDeviceDeleted(ctx, id, q.PollInterval, q.DeviceExists)
	}
	ch := make(chan struct{})
	q.mu.Lock()
	q.waiters[id] = append(q.waiters[id], ch)
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		ws := q.waiters[id]
		for i, w := range ws {
			if w == ch {
				q.waiters[id] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		if len(q.waiters[id]) == 0 {
			delete(q.waiters, id)
		}
		q.mu.Unlock()
	}()
	interval := q.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for {
		ok, err := q.DeviceExists(ctx, id)
		if err == nil && !ok {
			return nil
		}
		if errors.Is(err, ErrClosed) {
			return err
		}
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Close implements Monitor. It is final: a closed monitor never connects
// again, so that a goroutine that still holds it cannot take the socket from
// the monitor that replaces it.
func (q *QMP) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	if q.conn != nil {
		_ = q.conn.c.Close()
		q.conn = nil
	}
}
