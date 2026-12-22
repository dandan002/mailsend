-- Where to say that something happened to an agent's mail.
create table webhooks (
  id uuid primary key default gen_random_uuid(),
  org_id uuid not null references orgs(id),
  agent_id uuid not null references agents(id),
  url text not null,
  events text[] not null check (cardinality(events) > 0),
  secret_sealed bytea not null,
  created_at timestamptz not null default now()
);
create index webhooks_by_agent on webhooks (agent_id);

-- One event for one webhook. Made in the same transaction as what it's about, so neither exists without the other.
create table webhook_deliveries (
  id uuid primary key default gen_random_uuid(),
  webhook_id uuid not null references webhooks(id) on delete cascade,
  type text not null,
  message_id uuid references messages(id) on delete cascade,
  status text not null default 'pending' check (status in ('pending', 'delivered', 'failed')),
  attempts int not null default 0,
  next_attempt_at timestamptz default now(),
  -- How the last attempt went. What the other end said isn't kept: it could be something the agent shouldn't see.
  last_status int,
  last_error text,
  delivered_at timestamptz,
  created_at timestamptz not null default now()
);
create index webhook_deliveries_queue on webhook_deliveries (next_attempt_at) where status = 'pending';
create index webhook_deliveries_by_webhook on webhook_deliveries (webhook_id, created_at desc);
create index webhook_deliveries_by_age on webhook_deliveries (created_at);
create index webhook_deliveries_by_message on webhook_deliveries (message_id);
