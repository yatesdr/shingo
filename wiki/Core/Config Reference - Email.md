# Config Reference - Email

Everything on Core's **Config → Email** section (the section was named
Notifications until the daily reports joined; it is the email section).

## The settings

| Setting | What it does |
| --- | --- |
| Enabled | the master switch - off means Core sends nothing |
| Mail server / port | the SMTP host and port |
| TLS | send over TLS rather than plain SMTP |
| Username / password | the SMTP login; the password is write-only once saved |
| From address | what the mails are sent as |
| Send to | **the alert list** - who gets woken up |
| Report recipients | **the report list** - who gets briefed (the daily AMR reports ride this list alone) |
| Wait between alerts | the shortest gap between two alerts to one person |

The two lists are deliberately separate: an alert is who gets woken, a
report is who gets briefed. They are not the same people, and a report that
lands in an alert filter is a report that failed quietly.

## The test buttons

**Send a test…** opens the test modal. Everything it sends uses the mail
settings *on the page right now* - saved or not - so you can prove a draft
before saving it.

| Button | What arrives |
| --- | --- |
| Test email | a plain message: the mail server answers |
| Daily AMR report | yesterday's report, in the exact format the 6 AM send delivers |
| Fault / Fail / Cleared | the alert emails as the floor sees them |
| Fault, then cleared | two mails on one thread - check the threading |

The daily-report test rides the report recipients list; with that list empty
it falls back to Send to and says so in the answer.

## When the test fails

- **connection refused** - wrong host or port, or the mail server is down
- **EOF** - the server spoke TLS and Core answered plain (or the reverse); flip the TLS switch
- **no recipients** - fill Send to (or the report list for the report test)

## Related

- [[Core/Daily AMR Reports]]
- [[Runbook/Morning Checks]]
