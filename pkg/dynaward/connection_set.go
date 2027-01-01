package dynaward

import "sync/atomic"

// connectionSet holds multiple ForwardConnections to the same hostport,
// typically backed by different pods. It provides lock-free round-robin
// selection across healthy connections.
type connectionSet struct {
	conns []*ForwardConnection
	next  atomic.Uint64
}

// pick returns the next healthy connection using round-robin selection.
// Returns nil if no healthy connections exist.
func (cs *connectionSet) pick() *ForwardConnection {
	n := len(cs.conns)
	if n == 0 {
		return nil
	}

	start := cs.next.Add(1) - 1
	for i := range n {
		fc := cs.conns[(int(start)+i)%n]
		if fc.IsHealthy() {
			return fc
		}
	}
	return nil
}

// add appends a connection to the set.
func (cs *connectionSet) add(conn *ForwardConnection) {
	cs.conns = append(cs.conns, conn)
}

// remove removes a connection by pointer identity. Returns true if found.
func (cs *connectionSet) remove(conn *ForwardConnection) bool {
	for i, fc := range cs.conns {
		if fc == conn {
			cs.conns = append(cs.conns[:i], cs.conns[i+1:]...)
			return true
		}
	}
	return false
}

// len returns the number of connections in the set.
func (cs *connectionSet) len() int {
	return len(cs.conns)
}

// healthy returns the number of healthy connections in the set.
func (cs *connectionSet) healthy() int {
	count := 0
	for _, fc := range cs.conns {
		if fc.IsHealthy() {
			count++
		}
	}
	return count
}

// podUIDs returns the UIDs of all pods in the set, for use in exclusion
// lists during expansion.
func (cs *connectionSet) podUIDs() []string {
	uids := make([]string, len(cs.conns))
	for i, fc := range cs.conns {
		uids[i] = fc.PodUID
	}
	return uids
}

// closeAll closes all connections and nils the slice.
func (cs *connectionSet) closeAll() {
	for _, fc := range cs.conns {
		fc.Conn.Close()
	}
	cs.conns = nil
}
