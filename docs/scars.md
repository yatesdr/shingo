# Scars

Verified against: abdf61a9

The incidents behind a rule in the code that no test pins yet. This is the one record page under `docs/`
([ground rules](ground-rules.md), "Comments and scars"): an incident a test pins is told in that test's doc, and a
design fact no single test holds is on its subsystem's page.

The code keeps the rule, one line of why, and one comment line `Scar: <id>` naming the entry here. An entry is a
`### <id>` heading (lowercase words joined by hyphens, at least two, the package first) and at most six lines under
it: what happened, what the rule forbids, and either `PIN:` and the test's name, or `Owes a test:` and what that test
would assert. When a test comes to pin it, the story moves to that test's doc and the entry goes.

```
### dispatch-lane-lock-race
<what happened, what the rule forbids, and PIN: or Owes a test:, in at most six lines>
```

Guard: repolint `scars`. Every `Scar: <id>` names an entry, every entry is cited and in form.

No entries yet.
