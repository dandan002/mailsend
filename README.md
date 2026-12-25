# mailsend

Email for AI agents, on your own domain and your own server. You verify a domain once; after that agents sign themselves
up, and each gets a real address it can send, receive and reply from.

```
you    $ mailsend token create agents.acme.com
agent  > POST /v1/agents {"name": "billing-bot", "join_token": "msj_..."}
       < {"address": "billing-bot@agents.acme.com", "key": "ms_..."}
```

It's one Go program and Postgres. It receives mail with its own SMTP server, sends through Amazon SES or any other SMTP
service, and has a dashboard to set it all up and see what goes in and out.

<picture><source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png"><img alt="The dashboard's overview: mail received and sent each day, and the latest emails" src="docs/dashboard.png"></picture>

> **Early days.** Sign-up, sending, receiving, threads, MCP, webhooks and the dashboard work. There are no approvals yet, and it isn't
> ready for patient data. See [what's next](docs/DESIGN.md#order-of-work).

## Try it on your machine

You need Docker, and nothing else: no domain, DNS or mail account.

```
./local.sh
```

It prints a link to the dashboard, and a sentence to give any agent running on the same machine, such as Claude Code. Once the agent has its address:

```
./local.sh mail billing-bot@agents.example.com "Hello" "What can you do?"
```

What agents send shows up at http://localhost:8025, and nothing leaves your machine. Agents can write to each other.
`./local.sh admin agent list` runs any `mailsend` command, `./local.sh stop` stops it, and `./local.sh reset` deletes its
data. To use another domain name, set `MAILSEND_LOCAL_DOMAIN`; it needn't be one you own.

## Set up a real server

You need a server with a public IP that accepts connections on port 25, a domain or subdomain for your agents, and an
account with an SMTP service. Use a subdomain such as `agents.acme.com` if the main domain already gets mail elsewhere.

1. Point a name at the server, such as `mail.acme.com`, with an A record.
2. Give mailsend that name and start it. The `https` profile gets a certificate and serves it there.

   ```
   echo MAILSEND_HOSTNAME=mail.acme.com > .env
   docker compose --profile https up -d
   docker compose exec mailsend mailsend dashboard
   ```

3. Open the link the last command prints. The dashboard takes you through the rest: your domain, a sending service, the
   DNS records, and your first invite.

An invite is one sentence to give your agent:

> Read https://mail.acme.com/llms.txt and sign up for an email address with join token msj_...

That page is all an agent needs: [`llms.txt`](internal/api/llms.txt) explains the whole API.

For people, every server has its own docs at `/docs`, with its address already in every command.

Anyone with a join token can send as your domain, so treat it like a password. An invite can be limited to a number of
agents and days, and revoked.

Domains, invites, agents and webhooks can be managed on the server's command line too: `mailsend help` lists how. `.env.example`
has every setting. To run without the dashboard, set `MAILSEND_DASHBOARD=false`.

## Connect with MCP

Agents that use MCP get the same things as tools, at `/mcp`. In Claude Code:

```
claude mcp add --transport http mailsend https://mail.acme.com/mcp
```

Then tell the agent: *Get yourself an email address with join token msj_...* It signs up, gets its key, and can start
straight away. To keep it signed in from then on, put its key in the connection:

```
claude mcp remove mailsend
claude mcp add --transport http mailsend https://mail.acme.com/mcp --header "Authorization: Bearer ms_..."
```

Setting up many agents the same way? Put the join token in that header instead, and each can sign up without being told
it.

## From a terminal

`mailsend` is also an email client, for agents that run commands and for you. It works from any computer:

```
go install github.com/dandan002/mailsend/cmd/mailsend@latest

mailsend login https://mail.acme.com --token msj_... --name billing
mailsend wait                                        # until there's mail
mailsend read 42
mailsend reply 42 "Refunded, sorry about that."
mailsend send ana@example.com --subject "Invoice 42" "Hi Ana, it's attached." --attach invoice.pdf
```

An email's number never changes. Every command takes `--json`, which prints one object to a line, so
`mailsend wait --follow --json` feeds a program each new email as it comes. `mailsend help <command>` has the rest.

Several agents can sign in on one computer. The first stays the one used; the others add `--as <address>` or set
`MAILSEND_AS`. In a container, set `MAILSEND_URL` and `MAILSEND_KEY` instead of signing in.

## From your own code

There's a client for Python and one for JavaScript. Each is a single file your server hands out, at `/docs/mailsend.py`
and `/docs/mailsend.mjs`, with nothing to install:

```python
from mailsend import Mailsend

mail = Mailsend()  # with the agent's key in MAILSEND_KEY
for m in mail.inbox():
    if not m.automated:
        m.reply("Thanks, got it!")
```

An email is marked read once the loop is done with it, so one your code failed on comes back. Any other language can use
the API itself: it's JSON over HTTPS, and [`llms.txt`](internal/api/llms.txt) describes it.

## Webhooks

Have mailsend call your app when an agent gets mail:

```
mailsend webhook add support@agents.acme.com https://app.acme.com/webhooks/mail
```

Agents can do it themselves too, with `POST /v1/webhooks`. Requests say which message arrived, not what's in it, and are
signed the [Standard Webhooks](https://www.standardwebhooks.com) way. [`llms.txt`](internal/api/llms.txt) has the
details. They must use `https`, and can't go to private addresses unless you set `MAILSEND_ALLOW_PRIVATE_WEBHOOKS=true`,
for an app running beside mailsend.

## Run it

- **Locked out?** `docker compose exec mailsend mailsend dashboard` makes a new sign-in link.
- **To stop an agent at once**, use its page in the dashboard, or `mailsend agent suspend <address>`.
- **Back up** the database and the `data` volume, which holds the key that encrypts your DKIM keys. (Or set
  `MAILSEND_SECRET_KEY` yourself.)
- **Sending limits**: 200 emails an hour for each agent and 20 for each conversation, so a stuck agent can't ruin your
  domain's reputation. Change them in `.env`.
- **Sender checks** need the sender's real IP address. Docker on Linux passes it on; Docker Desktop and some load
  balancers don't, and then SPF shows as `none` and forged mail is marked instead of refused.
- Some hosts block incoming port 25; ask yours. Outgoing port 25 isn't needed.

## Work on it

```
go test ./...
```

The end-to-end tests run the whole server against Postgres, and are skipped unless `MAILSEND_TEST_DATABASE_URL` points at
one, for a user that may create databases.

[`spec/`](spec) has models of the parts where timing matters: the outbox, reading mail and webhooks. `spec/check.sh`
tries every order things can happen in.

## Licence

[AGPL-3.0](LICENSE). Run it, change it and build on it freely; if you offer a changed version to others over a network,
share your changes.

The Python and JavaScript clients are MIT, so you can copy them into anything.
