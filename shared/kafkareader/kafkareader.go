// Package kafkareader holds what Core's and the Edge's kafka-go readers must
// agree on, so the two sides cannot drift: a restart's deaf time is set by it
// on either side, and an operator waits it out at the station whichever side
// restarted. Each module builds its readers in one constructor of its own
// (messaging.newReader), and each module's TestReaders_TakeTheSharedSettings
// reads the value off the readers it builds.
package kafkareader

import "time"

// MaxWait is how long a reader lets the broker hold a fetch on a quiet topic.
// kafka-go's Reader.Close waits out the fetch in flight, so a reader's close
// took up to kafka-go's 10 s default: the restart probe measured the Edge's
// stop at 6.65 to 9.50 s and Core's up to 17.8 s, held in those closes; at
// 0.5 s on every reader, 0.55 to 0.85 s and 0.47 to 1.20 s. A message is
// still read as soon as it lands (MinBytes is kafka-go's 1); the cost is an
// idle fetch every 0.5 s per reader.
const MaxWait = 500 * time.Millisecond
