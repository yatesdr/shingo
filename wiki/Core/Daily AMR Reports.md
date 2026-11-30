# Daily AMR Reports

Two reports the floor ruled on, served by Core at `/daily-report` and emailed
once a day at 6 AM plant time: **Daily AMR Confidence** and **Most Issue-Prone
AMRs**. Every number in them is read from what the plant already records - the
confidence roll-up, the robot poll's hourly buckets, the alarm onsets, and the
orders table - so the reports cannot disagree with the plant: they are views
of history, not polls of live robots.

## Daily AMR Confidence

One row per robot: yesterday's mean confidence from the nightly roll-up, the
seven-day trend, the sample count, and the flag. The flagging line is **70**:
at or above is good, below reads INVESTIGATE.

A robot the roll-up never saw renders "no reading", never a zero.

## Most Issue-Prone AMRs

The same robots, ranked worst-first: **alarms**, then **faulted orders**, then
**blocked time**. Each robot's faulted orders are listed under it with their
IDs and the time they stopped - which order faulted and at what point.

A faulted order is an issue *while this robot was working it* - not always the
robot's fault (a blocked lane, a missing bin). The report says so on the page.

A robot with no signals is not on the list at all: a clean day is a finding,
not padding.

## The email

One email a day at the configured hour (default 6 AM, plant timezone) to the
**Report recipients** list - Config → Email → Report recipients. That list is
deliberately separate from the alert "Send to" list: a report is who gets
briefed, an alert is who gets woken.

To see the exact email a manager will get, use the test button: Config →
Email → Send a test… → **Daily AMR Report**. It sends yesterday's report in
the exact format the scheduled send delivers.

## Reading the page

`/daily-report` shows yesterday (plant-local) by default; the arrows or
`?day=YYYY-MM-DD` walk to any other day. Every empty section says so in a
sentence - an empty section is a fact about the plant, never a rendering
error.
