# Config Reference - Notifications

Everything on Core's **Config → Notifications** section: the email alerts
the system sends when orders fault, fail, or clear.

## The settings

| Setting | What it does |
| --- | --- |
| Enabled | the master switch - off means Core sends nothing |
| Mail server / port | the SMTP host and port |
| TLS | send over TLS rather than plain SMTP |
| Username / password | the SMTP login; the password is write-only once saved |
| From address | what the mails are sent as |
| Send to | everyone the alerts go to |
| Wait between alerts | the shortest gap between two alerts to one person |

## The test buttons

**Send a test…** opens the test modal. Everything it sends uses the mail
settings *on the page right now* - saved or not - so you can prove a draft
before saving it.

| Button | What arrives |
| --- | --- |
| Test email | a plain message: the mail server answers |
| Fault alert | what goes out when an order faults |
| Fail alert | what goes out when an order fails |
| Fault cleared | what goes out when a fault clears |
| Fault, then cleared | two emails a moment apart on one thread - check the threading |

## When the test fails

- **connection refused** - wrong host or port, or the mail server is down
- **EOF** - the server spoke TLS and Core answered plain (or the reverse); flip the TLS switch
- **no recipients** - fill Send to

## Related

- [[Runbook/Morning Checks]]
