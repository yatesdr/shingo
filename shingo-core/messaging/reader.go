package messaging

// reader.go — the one place Core builds a kafka-go reader. Every reader takes
// kafkareader.MaxWait, the value the Edge's take too, so a reader's close
// waits out half a second of fetch, not ten. Nothing else in the module may
// call kafka.NewReader or write a kafka.ReaderConfig.
// PIN: TestKafkaReaders_AreBuiltOnlyInReaderGo, TestReaders_TakeTheSharedSettings

import (
	"github.com/segmentio/kafka-go"

	"shingo/shared/kafkareader"
	"shingocore/config"
)

// newReader builds rc with kafkareader.MaxWait.
func newReader(rc kafka.ReaderConfig) *kafka.Reader {
	rc.MaxWait = kafkareader.MaxWait
	return kafka.NewReader(rc)
}

// newGroupReader is the reader of topic in Core's consumer group, from k
// (Subscribe's, and the read loop's after a read error). logf and errf are
// kafka-go's Logger and ErrorLogger for the group's events.
//
// Its session timeout is kafka-go's 30 s, not the Edge's 10 s: Core commits after
// the handler, so one killed with an ask in hand is given it again about then. An
// ask acted on with no answer recorded is acted on again (asks.Server.replayed),
// and a loader.retrieve could order twice. By then it should have expired
// (protocol.AskTTL); a person's never does, and what it says was seen stops its
// second order (dispatch orderedSince).
// PIN: TestReaders_TakeTheSharedSettings
func newGroupReader(k config.KafkaConfig, topic string, logf, errf kafka.LoggerFunc) *kafka.Reader {
	return newReader(kafka.ReaderConfig{
		Brokers:     k.Brokers,
		Topic:       topic,
		GroupID:     k.GroupID,
		Logger:      logf,
		ErrorLogger: errf,
	})
}

// newEphemeralReader opens a reader of the topic's one partition with NO
// consumer group, positioned at the LAST offset: it sees only what is published
// after it starts, so a reader started again after an outage replays nothing.
//
// The reader positions itself (SetOffset): kafka-go reads the start offset in a
// reader's config only for a consumer group, and a reader without one starts
// at the FIRST offset unless told otherwise, which on this topic is up to six
// minutes of history.
func newEphemeralReader(brokers []string, topic string) *kafka.Reader {
	r := newReader(kafka.ReaderConfig{
		Brokers:   brokers,
		Topic:     topic,
		Partition: 0,
	})
	// Cannot fail on a reader that has not started (no group, not closed).
	_ = r.SetOffset(kafka.LastOffset)
	return r
}
