# Morning Checks

The five-minute walk an operator or lead does before the line starts. Every
check names where in Shingo it happens - if a check can't be done from a
screen, the page says so and says who to call.

## 1. The fleet is whole

Open **Robots** on Core (`/robots`). Every AMR on shift reads **available** or
**charging** with a battery above 50. A robot that reads **offline** or
**error**: notify the AMR team before anything else.

| Read on the tile | Meaning | Action |
| --- | --- | --- |
| available | ready for work | nothing |
| charging | on a charge point by choice | nothing |
| error | a fault is latched | read the alarm, notify the AMR team |
| offline | Shingo hears nothing from it | check the robot's power, then notify the AMR team |

## 2. The lines have stock

On each Edge's **Production page**, the line's tiles read green on their
stock: the counted slots show their counts, nothing flashes red. A red tile
with **NOW** means the line is stopped waiting for that cart - deal with it
first.

## 3. The part counters are counting

On each **Process page** (Edge), the part counter card ticks as the line
runs. A part counter that stopped while the line runs is the loudest problem
on the floor - the strip tells you which tag it cannot read or which counter
it cannot place.

## 4. Nothing is stuck

The Orders board shows no order sitting in **queued** older than a few
minutes. A stuck order's row names its reason - the demand-episodes page
explains the system side.

## Related

- [[Edge/Station Screens]]
- [[Runbook/When Things Stall]]
