-- Everything lives in its own schema. Supabase publishes the "public" schema
-- through its Data API, so keeping tables out of it means nobody can read them
-- with the browser key. Row level security is switched on as a second lock:
-- the app connects as the table owner and is not affected by it.
create schema if not exists app;

create table app.users (
  id bigint generated always as identity primary key,
  email text not null unique check (email = lower(email)),
  role text check (role in ('creator', 'brand', 'admin')),
  created_at timestamptz not null default now()
);

create table app.sessions (
  token_hash bytea primary key,
  user_id bigint not null references app.users on delete cascade,
  expires_at timestamptz not null
);
create index on app.sessions (user_id);

create table app.creators (
  user_id bigint primary key references app.users on delete cascade,
  slug text not null unique,
  display_name text not null,
  bio text not null default '',
  home_city text not null default '',
  niches text[] not null default '{}',
  languages text[] not null default '{}',
  price_inr int not null default 0 check (price_inr >= 0),
  listed boolean not null default true,
  created_at timestamptz not null default now()
);

create table app.brands (
  user_id bigint primary key references app.users on delete cascade,
  company text not null,
  city text not null default '',
  website text not null default '',
  about text not null default '',
  reg_type text not null default 'gstin' check (reg_type in ('gstin', 'udyam', 'fssai', 'shop')),
  reg_number text not null default '',
  proof_note text not null default '',
  status text not null default 'pending' check (status in ('pending', 'verified', 'rejected', 'frozen')),
  status_note text not null default '',
  reviewed_by bigint references app.users on delete set null,
  reviewed_at timestamptz
);

-- Route 1: accounts connected by login. Tokens are encrypted by the app.
create table app.accounts (
  id bigint generated always as identity primary key,
  creator_id bigint not null references app.creators on delete cascade,
  platform text not null check (platform in ('instagram', 'youtube')),
  external_id text not null,
  app_scoped_id text not null default '',
  handle text not null,
  access_token bytea,
  refresh_token bytea,
  token_expires_at timestamptz not null,
  last_attempt_at timestamptz not null default now(),
  last_synced_at timestamptz,
  problem text not null default '',
  unique (platform, external_id),
  unique (creator_id, platform)
);
create index on app.accounts (last_attempt_at);

-- Route 2: a live call where the creator opens their Insights.
create table app.calls (
  id bigint generated always as identity primary key,
  creator_id bigint not null references app.creators on delete cascade,
  platform text not null check (platform in ('instagram', 'youtube')),
  handle text not null,
  availability text not null,
  status text not null default 'requested' check (status in ('requested', 'scheduled', 'done', 'cancelled')),
  scheduled_at timestamptz,
  meeting_url text not null default '',
  note text not null default '',
  created_at timestamptz not null default now()
);
create unique index one_open_call on app.calls (creator_id, platform) where status in ('requested', 'scheduled');

-- Every reading of a creator's audience, from either route.
create table app.snapshots (
  id bigint generated always as identity primary key,
  creator_id bigint not null references app.creators on delete cascade,
  platform text not null check (platform in ('instagram', 'youtube')),
  source text not null check (source in ('login', 'call')),
  handle text not null,
  followers int not null check (followers >= 0),
  median_views int not null check (median_views >= 0),
  engagement_pct numeric(6, 2) not null check (engagement_pct >= 0),
  audience jsonb not null,
  notes text[] not null default '{}',
  captured_at timestamptz not null default now(),
  expires_at timestamptz not null,
  checked_by bigint references app.users on delete set null
);
create index on app.snapshots (creator_id, platform, captured_at desc);

-- One usable reading per creator and platform. Login data wins over a call.
-- If the login gave no cities, the cities seen on a call fill the gap.
create view app.current_snapshots as
select distinct on (s.creator_id, s.platform)
  s.id, s.creator_id, s.platform, s.source, s.handle, s.followers, s.median_views, s.engagement_pct,
  case when s.source = 'login' and coalesce(s.audience -> 'cities', 'null') in ('null', '{}') then
    jsonb_set(s.audience, '{cities}', coalesce((
      select k.audience -> 'cities' from app.snapshots k
      where k.creator_id = s.creator_id and k.platform = s.platform and k.source = 'call' and k.expires_at > now()
      order by k.captured_at desc limit 1), '{}'))
  else s.audience end as audience,
  s.notes, s.captured_at, s.expires_at
from app.snapshots s
where s.expires_at > now()
order by s.creator_id, s.platform, (s.source = 'login') desc, s.captured_at desc;

create table app.briefs (
  id bigint generated always as identity primary key,
  brand_id bigint not null references app.brands on delete cascade,
  title text not null,
  details text not null,
  deliverables text not null,
  platform text not null check (platform in ('instagram', 'youtube')),
  budget_inr int not null check (budget_inr >= 0),
  region text not null,
  min_local_pct int not null default 0 check (min_local_pct between 0 and 100),
  gender text not null default '' check (gender in ('', 'female', 'male')),
  min_gender_pct int not null default 0 check (min_gender_pct between 0 and 100),
  age text not null default '',
  min_age_pct int not null default 0 check (min_age_pct between 0 and 100),
  min_views int not null default 0 check (min_views >= 0),
  niches text[] not null default '{}',
  languages text[] not null default '{}',
  must text[] not null default '{}',
  deadline date,
  status text not null default 'open' check (status in ('open', 'closed')),
  created_at timestamptz not null default now()
);
create index on app.briefs (brand_id);
create index on app.briefs (status, created_at desc);

create table app.matches (
  brief_id bigint not null references app.briefs on delete cascade,
  creator_id bigint not null references app.creators on delete cascade,
  score numeric(5, 2) not null,
  access text not null,
  detail jsonb not null,
  computed_at timestamptz not null default now(),
  primary key (brief_id, creator_id)
);
create index on app.matches (creator_id, score desc);

create table app.saved_briefs (
  creator_id bigint not null references app.creators on delete cascade,
  brief_id bigint not null references app.briefs on delete cascade,
  primary key (creator_id, brief_id)
);

-- A creator's pitch or a brand's invite. The numbers are frozen here so both
-- sides can see what was true when it was sent.
create table app.requests (
  id bigint generated always as identity primary key,
  brief_id bigint not null references app.briefs on delete cascade,
  creator_id bigint not null references app.creators on delete cascade,
  kind text not null check (kind in ('pitch', 'invite')),
  message text not null,
  price_inr int not null check (price_inr >= 0),
  status text not null default 'pending' check (status in ('pending', 'saved', 'accepted', 'declined')),
  score numeric(5, 2) not null,
  detail jsonb not null,
  stats jsonb not null,
  created_at timestamptz not null default now(),
  expires_at timestamptz not null,
  unique (brief_id, creator_id)
);
create index on app.requests (creator_id, created_at desc);

create table app.messages (
  id bigint generated always as identity primary key,
  request_id bigint not null references app.requests on delete cascade,
  sender_id bigint not null references app.users on delete cascade,
  body text not null,
  created_at timestamptz not null default now()
);
create index on app.messages (request_id, id);

create table app.deals (
  id bigint generated always as identity primary key,
  request_id bigint not null unique references app.requests on delete cascade,
  status text not null default 'agreed'
    check (status in ('agreed', 'in_review', 'approved', 'live', 'paid', 'complete', 'cancelled')),
  price_inr int not null,
  draft_url text not null default '',
  feedback text not null default '',
  live_url text not null default '',
  result_views int not null default 0,
  cancelled_by text not null default '' check (cancelled_by in ('', 'creator', 'brand')),
  updated_at timestamptz not null default now()
);

create table app.reviews (
  deal_id bigint not null references app.deals on delete cascade,
  author text not null check (author in ('creator', 'brand')),
  rating int not null check (rating between 1 and 5),
  comment text not null default '',
  created_at timestamptz not null default now(),
  primary key (deal_id, author)
);

-- Proof that a deletion request from Meta was carried out. Holds no user data.
create table app.deletions (
  code text primary key,
  created_at timestamptz not null default now()
);

do $$
declare t text;
begin
  for t in select tablename from pg_tables where schemaname = 'app' loop
    execute format('alter table app.%I enable row level security', t);
  end loop;
end $$;
