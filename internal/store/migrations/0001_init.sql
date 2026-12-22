-- Every row belongs to an org. A self-hosted server has one, "default"; a hosted one has one per customer.
create table orgs (
  id uuid primary key default gen_random_uuid(),
  name text not null unique,
  created_at timestamptz not null default now()
);

create table domains (
  id uuid primary key default gen_random_uuid(),
  org_id uuid not null references orgs(id),
  name text not null check (name = lower(name)),
  verify_token text not null,
  dkim_selector text not null,
  dkim_key_sealed bytea not null,
  dkim_public text not null,
  verified_at timestamptz,
  created_at timestamptz not null default now(),
  unique (org_id, name)
);
-- Anyone may claim a domain, but only one org can have proved it's theirs.
create unique index domains_verified_name on domains (name) where verified_at is not null;

create table join_tokens (
  id uuid primary key default gen_random_uuid(),
  org_id uuid not null references orgs(id),
  domain_id uuid not null references domains(id),
  token_hash bytea not null unique,
  label text not null default '',
  max_uses int check (max_uses > 0),
  uses int not null default 0,
  expires_at timestamptz,
  revoked_at timestamptz,
  created_at timestamptz not null default now()
);

-- An agent is one mailbox and one key.
create table agents (
  id uuid primary key default gen_random_uuid(),
  org_id uuid not null references orgs(id),
  domain_id uuid not null references domains(id),
  join_token_id uuid references join_tokens(id),
  local_part text not null check (local_part = lower(local_part)),
  display_name text not null default '',
  description text not null default '',
  key_hash bytea not null unique,
  suspended_at timestamptz,
  created_at timestamptz not null default now(),
  unique (domain_id, local_part)
);

-- Mail to an address nobody has goes to this agent, if there is one.
alter table domains add column catch_all_agent_id uuid references agents(id);

create table threads (
  id uuid primary key default gen_random_uuid(),
  org_id uuid not null references orgs(id),
  agent_id uuid not null references agents(id),
  subject text not null,
  last_message_at timestamptz not null default now(),
  created_at timestamptz not null default now()
);
create index threads_recent on threads (agent_id, last_message_at desc);

create table messages (
  id uuid primary key default gen_random_uuid(),
  -- The order messages arrived in, for "anything after this?". Given out under a per-agent lock, so it never goes back.
  seq bigint generated always as identity,
  org_id uuid not null references orgs(id),
  agent_id uuid not null references agents(id),
  thread_id uuid not null references threads(id),
  direction text not null check (direction in ('in', 'out')),
  status text not null check (status in ('received', 'queued', 'sent', 'failed')),
  message_id text not null default '',
  -- The id the relay gave it: SES replaces Message-ID with its own, and replies name that one.
  provider_id text,
  in_reply_to text[] not null default '{}',
  refs text[] not null default '{}',
  from_addr text not null,
  from_name text not null default '',
  reply_to text[] not null default '{}',
  to_addrs text[] not null default '{}',
  cc_addrs text[] not null default '{}',
  bcc_addrs text[] not null default '{}',
  -- The envelope recipients this agent got it for.
  delivered_to text[] not null default '{}',
  subject text not null default '',
  body_text text not null default '',
  body_html text not null default '',
  -- What the sender wrote, without the history quoted below it.
  new_text text not null default '',
  automated boolean not null default false,
  sender_verified boolean not null default false,
  spf text not null default '',
  dkim text not null default '',
  dmarc text not null default '',
  raw bytea not null,
  size int not null,
  dedupe bytea,
  idempotency_key text,
  request_hash bytea,
  read_at timestamptz,
  -- Recipients still to reach, and those the relay refused, with why.
  pending_rcpts text[] not null default '{}',
  refused text[] not null default '{}',
  attempts int not null default 0,
  next_attempt_at timestamptz,
  last_error text,
  sent_at timestamptz,
  created_at timestamptz not null default now()
);
create unique index messages_dedupe on messages (agent_id, dedupe) where dedupe is not null;
create unique index messages_idempotency on messages (agent_id, idempotency_key) where idempotency_key is not null;
create index messages_by_seq on messages (agent_id, seq);
create index messages_by_thread on messages (thread_id, seq);
create index messages_by_message_id on messages (agent_id, message_id);
create index messages_by_refs on messages using gin (refs);
create index messages_by_provider_id on messages (agent_id, provider_id) where provider_id is not null;
create index messages_queue on messages (next_attempt_at) where status = 'queued';
create index messages_sent_recently on messages (agent_id, created_at) where direction = 'out';

-- What's attached. The bytes stay in the message's raw source.
create table attachments (
  id uuid primary key default gen_random_uuid(),
  message_id uuid not null references messages(id) on delete cascade,
  idx int not null,
  filename text not null,
  content_type text not null,
  content_id text not null default '',
  inline boolean not null default false,
  size int not null,
  unique (message_id, idx)
);
