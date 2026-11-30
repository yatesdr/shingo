# Morning Checks

The five-minute walk an operator or lead does before the line starts. Every
check names where in Shingo it happens - if a check can't be done from a
screen, the page says so and says who to call.

## 1. The fleet is whole

Open **Robots** on Core (`/robots`). Every AMR on shift reads **available** or
**charging** with a battery above 50. A robot that reads **offline** or
**error** goes to the shift lead before anything else.

| Read on the tile | Meaning | Action |
| --- | --- | --- |
| available | ready for work | nothing |
| charging | on a charge point by choice | nothing |
| error | a fault is latched | read the alarm, call maintenance |
| offline | Shingo hears nothing from it | check the robot's power, then the fleet |

## 2. The lines have stock

Each line's board (Edge, the loader board) reads green on its empties: the
counted slots show their counts, nothing flashes red. A red tile with **NOW**
means the line is stopped waiting for that cart - deal with it first.

## 3. Yesterday's report

`/daily-report` on Core. Two things to read: any robot flagged
**INVESTIGATE** under Daily AMR Confidence, and the top of the Most
Issue-Prone table. If the same robot tops the list two days running, that is
a maintenance conversation, not a coincidence.

## 4. The press counters are counting

On each press process page, the counter card ticks as the press strokes. A
counter that stopped while the press runs is the loudest problem on the floor
- see [[Edge/Station Screens]] for what the strip tells you.

## 5. Nothing is stuck

The Orders board shows no order sitting in **queued** older than a few
minutes. A stuck order's row names its reason - [[Core/Daily AMR Reports]]
and the demand-episodes page explain the system side.

## Related

- [[Edge/Station Screens]]
- [[Core/Daily AMR Reports]]
