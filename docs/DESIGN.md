# Design

## What it's for

Agents need mailboxes. Hosted services charge by the mailbox, and not all will sign the agreement HIPAA asks for. Mailsend is
the version you run yourself, where the only person needed is whoever verifies the domain.

Two things set it apart from other open-source projects, and win when there's a trade-off:

1. **Agents sign themselves up.** An agent goes from a URL and a token to a working address in one request, from
   instructions the server itself serves.
2. **It can be run to HIPAA's standard.** Mail touches only your server and one relay, which can be under an agreement.

## Decisions

| | |
|---|---|
| Who it's for first | Our own agents, and anyone with a domain who wants to run it. Not strangers' agents |
| Signing up | Needs a join token, made by the operator for one domain. Open sign-up would let spammers use the domain |
| What agents may do | Anything a person with a mailbox may: write to anyone, receive, reply. No approval by default |
| Limits | Emails an hour, for each agent and each conversation. They're for accidents, such as two bots answering each other |
| Receiving | A built-in SMTP server from the start. SES receiving comes later, for hosts that can't open port 25 |
| Sending | Through a relay, SES or other. New servers sending directly are mostly treated as spam, and many hosts block it |
| Agents' side | An API with one-file clients for Python and JavaScript, the same as MCP tools, and a command line that signs in to a server from anywhere |
| People's side | A dashboard for setting up and seeing what goes in and out, and a command line for the same setup. Approvals next. A full mail client may come later |
| Hosted version | Possible later, so every row belongs to an org from the start. Self-hosted servers have one, `default` |
| Licence | AGPL-3.0, so a hosted copy has to share its changes |
| Stack | Go and Postgres: one small program to run, and Postgres doubles as the queue and the wake-up signal |

## How it works

```
the internet ──25──▶ SMTP server ─▶ check sender ─▶ parse, thread ─▶ Postgres ─▶ wakes the waiting agent
                                                                        ▲
agent ──HTTPS──▶ API ─▶ write, sign ─▶ outbox ──────────────────────────┘─▶ relay ──▶ the internet
```

- **An agent is one mailbox and one key.** The key opens nothing else. A domain can also have a catch-all agent, which
  gets mail for every address nobody has. Addresses that can prove control of a domain to certificate authorities, such
  as `admin@`, can't be signed up for or caught.
- **Threads** follow `In-Reply-To` and `References`, never the subject. SES replaces the Message-ID of what it sends, so
  the id it gives back is kept, and replies naming it are matched. DKIM signatures leave out the two headers SES
  replaces, and addresses are written the way it would rewrite them. Bounces join the conversation of the email they
  return.
- **Checking senders.** SPF, DKIM and DMARC boil down to `sender_verified`: did the From domain really send this? Mail
  that fails when its domain asks for rejection is refused; the rest is delivered and marked.
- **`new_text`** is the message without the history quoted below it, and **`automated`** marks mail not to answer.
- **Waiting.** `GET /v1/messages?wait=60` returns the moment mail arrives. Agents often have no address a webhook could
  reach. `seq` is given out under a lock for each agent, so following along with `after` never skips a message.
- **The outbox** tries again for about a day when the relay is unreachable or says "later", for each recipient
  separately. If the server dies in the instant between the relay taking an email and that being recorded, it's sent
  twice rather than not at all.
- **MCP** is served at `/mcp` by the same program, over the same code as the REST API. It keeps nothing between requests.
  A connection's login is usually fixed before an agent has a key, so without one the tools take the key as an argument:
  an agent can sign up and carry on without anyone changing its settings.
- **Webhooks** are queued in the same transaction as the message they're about, so neither exists without the other, and
  tried again for about a day. They go only to public addresses, checked as each connection is made, so an agent that's
  been tricked can't use the server to reach the network it's on. Whoever runs it can lift that.
- **The dashboard** is plain HTML from the same program, with nothing to build. One password signs in, and links made on
  the command line, which is how the first person proves the server is theirs. Emails are written by strangers, so their
  HTML is shown in a frame that can't run scripts or load anything, so opening one tells its sender nothing.
- **DNS checks** ask the domain's own name servers first. Others may remember for half an hour that a record wasn't there.
  Verified domains are checked again every hour. Getting no answer never counts as a missing record.
- **When things overlap.** Workers can crash, or be so slow that another takes over. `spec/` models what happens then in
  TLA+, and `internal/e2e/orderings_test.go` runs the real code through every order of the same small cases.
- **Logs** never have addresses, subjects or bodies.

## HIPAA

No software is HIPAA compliant by itself: it depends on how it's run and the agreements behind it. The aim is
"HIPAA-ready", with a guide to the rest. What that still needs:

- [ ] message content encrypted in the database, not only on disk
- [ ] a record of every time a message is read, and by which key
- [ ] retention: delete mail after a set time
- [ ] TLS required on the way in, and an explicit choice about recipients whose servers lack it
- [x] webhooks that say mail arrived without saying what's in it
- [ ] the guide: agreements with the host, the relay, and whoever runs the model reading the mail

## Order of work

1. **Sign-up, sending, receiving and threads over REST.** Done.
2. **MCP server and signed webhooks.** Done. Next, approvals: an optional setting that holds an agent's mail to new
   people, with a small page to approve or reject it.
3. **First real deployment**, moving an existing product's agent off a hosted service.
4. **SES receiving**, for hosts without port 25.
5. **HIPAA-ready**: the list above.

Later, maybe: a hosted version, a mail client, delivery reports from SES, full-text search.
