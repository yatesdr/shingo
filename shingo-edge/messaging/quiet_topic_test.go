package messaging

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/protocol"
	"github.com/segmentio/kafka-go/protocol/apiversions"
	"github.com/segmentio/kafka-go/protocol/fetch"
	"github.com/segmentio/kafka-go/protocol/findcoordinator"
	"github.com/segmentio/kafka-go/protocol/heartbeat"
	"github.com/segmentio/kafka-go/protocol/joingroup"
	"github.com/segmentio/kafka-go/protocol/leavegroup"
	"github.com/segmentio/kafka-go/protocol/listoffsets"
	"github.com/segmentio/kafka-go/protocol/metadata"
	"github.com/segmentio/kafka-go/protocol/offsetfetch"
	"github.com/segmentio/kafka-go/protocol/syncgroup"

	"shingo/protocol/testutil"
	"shingo/shared/kafkareader"
	"shingoedge/config"
)

// quietBroker stands in for Kafka with one topic, "quiet", that never gets a
// message: it holds each fetch as long as the reader asks, and late past that,
// then answers it empty.
type quietBroker struct {
	port int32
	late time.Duration

	mu    sync.Mutex
	hold  time.Duration // the longest a fetch asked it to hold
	asked int           // the most fetches asked on one connection
}

func startQuietBroker(t *testing.T, late time.Duration) *quietBroker {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.MustNoErr(t, err, "listen")
	t.Cleanup(func() { l.Close() })
	b := &quietBroker{port: int32(l.Addr().(*net.TCPAddr).Port), late: late}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go b.serve(c)
		}
	}()
	return b
}

func (b *quietBroker) seen() (hold time.Duration, asked int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hold, b.asked
}

func (b *quietBroker) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for fetches := 0; ; {
		version, corr, _, msg, err := protocol.ReadRequest(r)
		if err != nil {
			return
		}
		if q, ok := msg.(*fetch.Request); ok {
			hold := time.Duration(q.MaxWaitTime) * time.Millisecond
			fetches++
			b.mu.Lock()
			b.hold, b.asked = max(b.hold, hold), max(b.asked, fetches)
			b.mu.Unlock()
			time.Sleep(hold + b.late)
			if _, err := c.Write(emptyFetchAnswer(corr)); err != nil {
				return
			}
			continue
		}
		res := b.answer(msg)
		if res == nil || protocol.WriteResponse(c, version, corr, res) != nil {
			return
		}
	}
}

// answer is the broker's side of everything but a fetch: one broker, one
// partition, and a group of one member, whose assignment is what it sent.
func (b *quietBroker) answer(msg protocol.Message) protocol.Message {
	switch q := msg.(type) {
	case *apiversions.Request:
		// Each request's api key and the newest version this broker reads.
		var keys []apiversions.ApiKeyResponse
		for key, newest := range map[int16]int16{1: 2, 2: 1, 3: 1, 8: 2, 9: 1, 10: 0, 11: 1, 12: 0, 13: 0, 14: 0, 18: 0} {
			keys = append(keys, apiversions.ApiKeyResponse{ApiKey: key, MaxVersion: newest})
		}
		return &apiversions.Response{ApiKeys: keys}
	case *metadata.Request:
		return &metadata.Response{ControllerID: 1,
			Brokers: []metadata.ResponseBroker{{NodeID: 1, Host: "127.0.0.1", Port: b.port}},
			Topics: []metadata.ResponseTopic{{Name: "quiet", Partitions: []metadata.ResponsePartition{
				{LeaderID: 1, ReplicaNodes: []int32{1}, IsrNodes: []int32{1}}}}}}
	case *findcoordinator.Request:
		return &findcoordinator.Response{NodeID: 1, Host: "127.0.0.1", Port: b.port}
	case *joingroup.Request:
		return &joingroup.Response{GenerationID: 1, ProtocolName: q.Protocols[0].Name, LeaderID: "m", MemberID: "m",
			Members: []joingroup.ResponseMember{{MemberID: "m", Metadata: q.Protocols[0].Metadata}}}
	case *syncgroup.Request:
		return &syncgroup.Response{Assignments: q.Assignments[0].Assignment}
	case *heartbeat.Request:
		return &heartbeat.Response{}
	case *leavegroup.Request:
		return &leavegroup.Response{}
	case *offsetfetch.Request:
		return &offsetfetch.Response{Topics: []offsetfetch.ResponseTopic{{Name: "quiet",
			Partitions: []offsetfetch.ResponsePartition{{CommittedOffset: 6}}}}}
	case *listoffsets.Request:
		at := int64(6)
		if q.Topics[0].Partitions[0].Timestamp == kafkago.FirstOffset {
			at = 0
		}
		return &listoffsets.Response{Topics: []listoffsets.ResponseTopic{{Topic: "quiet",
			Partitions: []listoffsets.ResponsePartition{{Timestamp: -1, Offset: at}}}}}
	}
	return nil
}

// emptyFetchAnswer is a fetch's answer with no message, version 2, written by
// hand: kafka-go's own writer gives an empty record set a form its reader does
// not take as empty.
func emptyFetchAnswer(corr int32) []byte {
	be := binary.BigEndian
	p := be.AppendUint32(nil, uint32(corr))
	p = be.AppendUint32(p, 0) // throttle
	p = be.AppendUint32(p, 1) // one topic
	p = append(be.AppendUint16(p, uint16(len("quiet"))), "quiet"...)
	p = be.AppendUint32(p, 1) // one partition
	p = be.AppendUint32(p, 0) // its number
	p = be.AppendUint16(p, 0) // no error
	p = be.AppendUint64(p, 6) // the high watermark: the reader's own offset
	p = be.AppendUint32(p, 0) // no messages
	return append(be.AppendUint32(nil, uint32(len(p))), p...)
}

// TestQuietTopic_TheReaderIsStillAndKeepsItsConnection runs the station's own
// group reader on a topic nothing is sent to. It writes no line for an empty
// answer: at one a fetch they were about 230,000 a day. A broker 0.8 s late with
// its answers keeps the reader's connection: at a MaxWait of 0.5 s each such
// answer ended it, with an error line and a new dial. And the broker is let hold
// a fetch for about half a second, so the reader does not ask without a pause.
//
// Core's reader takes the same MaxWait (TestReaders_TakeTheSharedSettings there)
// and drops the same lines (TestGroupLog_DropsTheRoutineLines).
func TestQuietTopic_TheReaderIsStillAndKeepsItsConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		late  time.Duration
		asked int // fetches on one connection: one more than the answers it outlived
	}{{0, 5}, {800 * time.Millisecond, 3}} {
		t.Run(fmt.Sprintf("answers %v late", tc.late), func(t *testing.T) {
			t.Parallel()
			b := startQuietBroker(t, tc.late)
			var mu sync.Mutex
			times := map[string]int{}
			count := func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				times[fmt.Sprintf(format, args...)]++
			}
			c := &Client{DebugLog: count}
			var m config.MessagingConfig
			m.Kafka.Brokers, m.Kafka.GroupID = []string{fmt.Sprintf("127.0.0.1:%d", b.port)}, "quiet-group"
			r := newGroupReader(m, "quiet", c.groupLog, count)
			kept := testutil.AssertEventually(t, 10*time.Millisecond, 20*time.Second, func() bool {
				_, asked := b.seen()
				return asked >= tc.asked
			})
			_ = r.Close()

			mu.Lock()
			defer mu.Unlock()
			hold, asked := b.seen()
			if !kept {
				t.Fatalf("the reader asked at most %d times on one connection, want %d: it hangs up on an answer %v late; "+
					"raise kafkareader.MaxWait (%v). Its lines: %v", asked, tc.asked, tc.late, kafkareader.MaxWait, times)
			}
			if hold < 400*time.Millisecond || hold > 600*time.Millisecond {
				t.Errorf("the broker may hold a quiet fetch for %v, want about 0.5 s (kafka-go keeps a second of "+
					"kafkareader.MaxWait, %v, for the answer's way back)", hold, kafkareader.MaxWait)
			}
			for line, n := range times {
				if n >= tc.asked-1 {
					t.Errorf("%d times in %d empty answers: %q — name it in kafkareader.Routine", n, asked-1, line)
				}
			}
		})
	}
}
