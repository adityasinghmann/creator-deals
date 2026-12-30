-- Either side of a deal can ask an admin for help, for example when the money
-- has not arrived.
create table app.reports (
  id bigint generated always as identity primary key,
  request_id bigint not null references app.requests on delete cascade,
  side text not null check (side in ('creator', 'brand')),
  body text not null,
  answer text not null default '',
  created_at timestamptz not null default now(),
  closed_at timestamptz
);
create unique index one_open_report on app.reports (request_id, side) where closed_at is null;
alter table app.reports enable row level security;
