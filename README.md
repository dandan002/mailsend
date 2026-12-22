# mailsend

Email for AI agents, on your own domain and your own server. You verify a domain once; after that agents sign themselves
up, and each gets a real address it can send, receive and reply from.

```
you    $ mailsend token create agents.acme.com
agent  > POST /v1/agents {"name": "billing-bot", "join_token": "msj_..."}
       < {"address": "billing-bot@agents.acme.com", "key": "ms_..."}
```

It's one Go program and Postgres. It receives mail with its own SMTP server and sends through Amazon SES or any other
SMTP service.

> **Early days.** Sign-up, sending, receiving and threads work. There's no MCP server, webhooks or approvals yet, and it
> isn't ready for patient data. See [what's next](docs/DESIGN.md#order-of-work).

## Set up

You need a server with a public IP that accepts connections on port 25, a domain or subdomain for your agents, and an
account with an SMTP service. Use a subdomain such as `agents.acme.com` if the main domain already gets mail elsewhere.

1. Point a name at the server, such as `mail.acme.com`, with an A record.
2. Fill in the settings and start it. The `https` profile gets a certificate and serves the API at that name.

   ```
   cp .env.example .env
   docker compose --profile https up -d
   ```

3. Add the domain, create the DNS records it prints, and check them. With SES, verify the domain there too.

   ```
   alias mailsend='docker compose exec mailsend mailsend'
   mailsend domain add agents.acme.com
   mailsend domain check agents.acme.com
   ```

4. Make a join token, and tell your agents what it prints:

   ```
   mailsend token create agents.acme.com
   ```

   > Read https://mail.acme.com/llms.txt and sign up for an email address with join token msj_...

That page is all an agent needs: [`llms.txt`](internal/api/llms.txt) explains the whole API.

Anyone with a join token can send as your domain, so treat it like a password. `--uses` and `--expires` limit one, and
`mailsend token revoke` ends it.

## Run it

- `mailsend help` lists every command. `mailsend agent suspend <address>` stops an agent at once.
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

## Licence

[AGPL-3.0](LICENSE). Run it, change it and build on it freely; if you offer a changed version to others over a network,
share your changes.
