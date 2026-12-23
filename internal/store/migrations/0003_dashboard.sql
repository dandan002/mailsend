-- Settings changed while running, encrypted with the server's secret key.
create table settings (
  key text primary key,
  value_sealed bytea not null,
  updated_at timestamptz not null default now()
);

-- Who's signed in to the dashboard, by the hash of their cookie.
create table dashboard_sessions (
  token_hash bytea primary key,
  expires_at timestamptz not null,
  created_at timestamptz not null default now()
);

-- One-time sign-in links, made on the command line.
create table dashboard_links (
  code_hash bytea primary key,
  expires_at timestamptz not null
);

create index messages_by_org on messages (org_id, seq desc);
create index messages_by_org_and_time on messages (org_id, created_at);

-- What the last look at a domain's DNS records found, since one that was right can go missing later.
alter table domains add column records_wrong int not null default 0;
alter table domains add column records_checked_at timestamptz;
