package dynaward

import (
	"testing"
	"time"
)

func TestConnectionSet_Pick_RoundRobin(t *testing.T) {
	conns := make([]*ForwardConnection, 3)
	for i := range conns {
		conns[i] = &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
			PodName:   string(rune('a' + i)),
		}
	}

	cs := &connectionSet{conns: conns}

	// 6 picks should cycle through a, b, c, a, b, c
	want := []string{"a", "b", "c", "a", "b", "c"}
	for i, w := range want {
		got := cs.pick()
		if got == nil {
			t.Fatalf("pick() %d = nil, want %q", i, w)
		}
		if got.PodName != w {
			t.Errorf("pick() %d = %q, want %q", i, got.PodName, w)
		}
	}
}

func TestConnectionSet_Pick_SkipsUnhealthy(t *testing.T) {
	healthy := &ForwardConnection{
		Conn:      newMockConnection(),
		StartTime: time.Now(),
		PodName:   "healthy",
	}

	closedConn := newMockConnection()
	closedConn.Close()
	unhealthy := &ForwardConnection{
		Conn:      closedConn,
		StartTime: time.Now(),
		PodName:   "unhealthy",
	}

	cs := &connectionSet{conns: []*ForwardConnection{unhealthy, healthy}}

	for range 4 {
		got := cs.pick()
		if got == nil {
			t.Fatal("pick() = nil, want healthy")
		}
		if got.PodName != "healthy" {
			t.Errorf("pick() = %q, want %q", got.PodName, "healthy")
		}
	}
}

func TestConnectionSet_Pick_AllUnhealthy(t *testing.T) {
	closedConn := newMockConnection()
	closedConn.Close()
	fc := &ForwardConnection{Conn: closedConn, StartTime: time.Now()}

	cs := &connectionSet{conns: []*ForwardConnection{fc}}

	if got := cs.pick(); got != nil {
		t.Errorf("pick() = %v, want nil", got)
	}
}

func TestConnectionSet_Pick_Empty(t *testing.T) {
	cs := &connectionSet{}
	if got := cs.pick(); got != nil {
		t.Errorf("pick() = %v, want nil", got)
	}
}

func TestConnectionSet_Remove(t *testing.T) {
	a := &ForwardConnection{Conn: newMockConnection(), StartTime: time.Now(), PodName: "a"}
	b := &ForwardConnection{Conn: newMockConnection(), StartTime: time.Now(), PodName: "b"}
	c := &ForwardConnection{Conn: newMockConnection(), StartTime: time.Now(), PodName: "c"}

	cs := &connectionSet{conns: []*ForwardConnection{a, b, c}}

	if !cs.remove(b) {
		t.Error("remove(b) = false, want true")
	}
	if cs.len() != 2 {
		t.Errorf("len() = %d, want 2", cs.len())
	}

	// b should not be found again
	if cs.remove(b) {
		t.Error("remove(b) second call = true, want false")
	}

	// remaining should be a and c
	if cs.conns[0] != a || cs.conns[1] != c {
		t.Errorf("remaining conns = [%s, %s], want [a, c]", cs.conns[0].PodName, cs.conns[1].PodName)
	}
}

func TestConnectionSet_PodUIDs(t *testing.T) {
	cs := &connectionSet{
		conns: []*ForwardConnection{
			{Conn: newMockConnection(), PodUID: "uid-1"},
			{Conn: newMockConnection(), PodUID: "uid-2"},
			{Conn: newMockConnection(), PodUID: "uid-3"},
		},
	}

	uids := cs.podUIDs()
	if len(uids) != 3 {
		t.Fatalf("podUIDs() len = %d, want 3", len(uids))
	}
	want := []string{"uid-1", "uid-2", "uid-3"}
	for i, w := range want {
		if uids[i] != w {
			t.Errorf("podUIDs()[%d] = %q, want %q", i, uids[i], w)
		}
	}
}

func TestConnectionSet_CloseAll(t *testing.T) {
	mocks := []*mockConnection{newMockConnection(), newMockConnection()}
	cs := &connectionSet{
		conns: []*ForwardConnection{
			{Conn: mocks[0], StartTime: time.Now()},
			{Conn: mocks[1], StartTime: time.Now()},
		},
	}

	cs.closeAll()

	if cs.conns != nil {
		t.Errorf("conns should be nil after closeAll, got %v", cs.conns)
	}
	for i, m := range mocks {
		if !m.closed {
			t.Errorf("mock[%d] should be closed", i)
		}
	}
}

func TestConnectionSet_Healthy(t *testing.T) {
	closedConn := newMockConnection()
	closedConn.Close()

	cs := &connectionSet{
		conns: []*ForwardConnection{
			{Conn: newMockConnection(), StartTime: time.Now()},
			{Conn: closedConn, StartTime: time.Now()},
			{Conn: newMockConnection(), StartTime: time.Now()},
		},
	}

	if got := cs.healthy(); got != 2 {
		t.Errorf("healthy() = %d, want 2", got)
	}
}
