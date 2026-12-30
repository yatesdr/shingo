// Package kafkareader holds what Core's and the Edge's kafka-go readers must
// agree on, so the two sides cannot drift: a restart's deaf time is set by it
// on either side, and an operator waits it out at the station whichever side
// restarted. Each module builds its readers in one constructor of its own
// (messaging.newReader), and each module's TestReaders_TakeTheSharedSettings
// reads the value off the readers it builds.
package kafkareader

import (
	"strings"
	"time"
)

// MaxWait is how long a reader waits for the answer to a fetch. kafka-go keeps
// a second of it back for the answer's way home and lets the broker hold a quiet
// topic's fetch for the rest, half a second here, which is also what a stop waits
// for (Reader.Close waits out the fetch in flight). A message is read as it lands.
//
// Never under a second: kafka-go then keeps back a quarter only, and an answer a
// little late ends the connection. Never just over a second: the broker would
// hold for next to nothing, and the reader would ask without a pause.
// PIN: TestQuietTopic_TheReaderIsStillAndKeepsItsConnection
const MaxWait = 1500 * time.Millisecond

// Routine reports whether format, a line for kafka-go's Logger, is one it writes
// again and again with nothing wrong: each offset committed, and each fetch the
// broker answered empty, about two a second on a quiet topic. Both modules'
// groupLog drop these; they would bury every other line of the log.
// PIN: TestQuietTopic_TheReaderIsStillAndKeepsItsConnection, TestGroupLog_DropsTheRoutineLines
func Routine(format string) bool {
	return strings.HasPrefix(format, "committed offsets") ||
		strings.HasPrefix(format, "no messages received from kafka")
}
