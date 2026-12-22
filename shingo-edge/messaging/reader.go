package messaging

// reader.go — the one place the Edge builds a kafka-go reader. Every reader
// takes kafkareader.MaxWait, the value Core's take too, so a reader's close
// waits out half a second of fetch, not ten; the group reader takes the
// session timeout the config names. Nothing else in the module may call
// kafkago.NewReader or write a kafkago.ReaderConfig.
// PIN: TestKafkaReaders_AreBuiltOnlyInReaderGo, TestReaders_TakeTheSharedSettings

import (
	kafkago "github.com/segmentio/kafka-go"

	"shingo/shared/kafkareader"
	"shingoedge/config"
)

// newReader builds rc with kafkareader.MaxWait.
func newReader(rc kafkago.ReaderConfig) *kafkago.Reader {
	rc.MaxWait = kafkareader.MaxWait
	return kafkago.NewReader(rc)
}

// newGroupReader is the reader of topic in this Edge's consumer group, from m
// (Subscribe's, and the read loop's after a read error), with its session
// timeout (KafkaConfig.SessionTimeoutOr, so no value that would panic kafka-go
// reaches NewReader). logf and errf are kafka-go's Logger and ErrorLogger for
// the group's events.
func newGroupReader(m config.MessagingConfig, topic string, logf, errf kafkago.LoggerFunc) *kafkago.Reader {
	return newReader(kafkago.ReaderConfig{
		Brokers:        m.Kafka.Brokers,
		Topic:          topic,
		GroupID:        m.Kafka.GroupID,
		SessionTimeout: m.Kafka.SessionTimeoutOr(),
		Logger:         logf,
		ErrorLogger:    errf,
	})
}

// newEphemeralReader opens a reader of the topic's one partition with NO
// consumer group, positioned at the LAST offset: it sees only what is published
// after it starts, so an Edge that comes back from an outage replays nothing.
//
// The reader positions itself (SetOffset): kafka-go reads the start offset in a
// reader's config only for a consumer group, and a reader without one starts
// at the FIRST offset.
func newEphemeralReader(brokers []string, topic string) *kafkago.Reader {
	r := newReader(kafkago.ReaderConfig{
		Brokers:   brokers,
		Topic:     topic,
		Partition: 0,
	})
	// Cannot fail on a reader that has not started (no group, not closed).
	_ = r.SetOffset(kafkago.LastOffset)
	return r
}
