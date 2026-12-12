package ubisoft

import (
	"encoding/binary"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/cmspeedau/gamedepot/internal/proto/downloadservicepb"
)

func downstreamFrame(t *testing.T, requestID uint32) []byte {
	t.Helper()
	inner, err := proto.Marshal(&downloadservicepb.Downstream{
		Response: &downloadservicepb.Rsp{RequestId: requestID},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 4+len(inner))
	binary.BigEndian.PutUint32(out[:4], uint32(len(inner)))
	copy(out[4:], inner)
	return out
}

func newTestConn() (*DemuxClient, *connState) {
	cs := &connState{
		nextID:            1,
		pending:           make(map[uint32]chan proto.Message),
		downstreamFactory: func() proto.Message { return &downloadservicepb.Downstream{} },
	}
	c := NewDemuxClient()
	c.connections[7] = cs
	return c, cs
}

// TestConnectionsHoldPointerStates pins the map's value type by reproducing the exact access
// pattern ServiceRequest uses. A map value is a copy, so with map[int]connState the
// `conn.nextID++` inside that function never reached the map and every request on a live
// connection carried id 1 — which is why the first live Ubisoft ingest died reporting
// "demux service request 1 timed out" after tens of thousands of mints.
func TestConnectionsHoldPointerStates(t *testing.T) {
	c := NewDemuxClient()
	c.connections[1] = &connState{nextID: 1, pending: make(map[uint32]chan proto.Message)}

	conn, ok := c.connections[1]
	if !ok {
		t.Fatal("connection not found")
	}
	conn.takeRequest()

	if again := c.connections[1]; again.nextID != 2 {
		t.Fatalf("nextID after one request = %d, want 2: the map must hold *connState or the id never advances",
			again.nextID)
	}
}

func TestRequestIdsAdvanceWithinAConnection(t *testing.T) {
	_, cs := newTestConn()
	var ids []uint32
	for i := 0; i < 3; i++ {
		id, _ := cs.takeRequest()
		ids = append(ids, id)
	}
	if len(ids) != 3 || ids[0] != 1 || ids[1] != 2 || ids[2] != 3 {
		t.Fatalf("request ids = %v, want 1,2,3 — a repeated id lets replies collide", ids)
	}
	if len(cs.pending) != 3 {
		t.Fatalf("pending = %d, want three distinct waiters", len(cs.pending))
	}
}

// TestLateReplyCannotSatisfyALaterRequest is the silent-corruption case the id bug allowed. A
// mint that times out is abandoned and its waiter removed; when the service eventually answers
// it, that reply must not be handed to whatever request is waiting next. With one id for every
// request it is, and the caller receives another path's URLs — which downloads fine, hashes
// wrong, and only shows up as a failed slice far from its cause.
func TestLateReplyCannotSatisfyALaterRequest(t *testing.T) {
	c, cs := newTestConn()
	id1, _ := cs.takeRequest()
	id2, ch2 := cs.takeRequest()

	c.removePending(7, id1)
	c.onConnectionData(7, downstreamFrame(t, id1))

	select {
	case got := <-ch2:
		t.Fatalf("the abandoned request's reply was delivered to request %d: %+v", id2, got)
	case <-time.After(20 * time.Millisecond):
	}

	c.onConnectionData(7, downstreamFrame(t, id2))
	select {
	case got := <-ch2:
		if got == nil {
			t.Fatal("nil reply delivered")
		}
	case <-time.After(time.Second):
		t.Fatal("the matching reply never reached its own waiter")
	}
}
