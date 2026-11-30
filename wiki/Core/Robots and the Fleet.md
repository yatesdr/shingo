# Robots and the Fleet

The Robots page (`/robots`) is the fleet at a glance: every AMR, where it
stands, what it is doing, and what it is complaining about.

## Reading a robot

- **Position** - the robot's current station on the map, live.
- **State** - available, on an order, charging, or error. An idle robot is
  dispatched to a park point (a PP station) by the fleet; a low battery sends
  it to a charge point (a CP) on its own.
- **Battery** - the level and whether it is charging. The fleet's charge
  runs are automatic; a robot below its floor goes to a CP without being
  asked.
- **Alarms** - the faults latched on the robot. An error state's alarm text
  is the maintenance conversation.

## The controls

- **Availability** - takes a robot out of the dispatch pool for maintenance
  without powering it down; bring it back the same way.
- **Retry / force-complete** - the recovery tools for a robot stuck on an
  order: retry re-runs the task; force-complete closes it as if done. Both
  are audit-logged; use them with the order's row open so you know exactly
  what you are closing.
- **Move** - a manual dispatch to a node, for repositioning.

## The robot map

The page draws the robots on the plant map with their lanes. A robot's
confidence (how sure it is of its localization) rides the map - a robot
whose confidence sags is a robot about to be wrong about where it is, and
the daily report tracks it per robot over time.

## The fleet's own mind

Dispatch is the fleet's decision. Shingo asks for moves; the fleet picks the
robot, the route, and the parking. When two robots and one job disagree, the
fleet's answer is the one on the map - the Orders board shows what Shingo
asked for, the Robots page shows what the fleet did about it.

## Related

- [[Core/Daily AMR Reports]] - the per-robot confidence and issue tracking
- [[Runbook/Morning Checks]]
