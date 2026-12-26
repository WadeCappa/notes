-- Applied to whichever database the connection is already on, rather than
-- creating one. The database and its owning role are provisioned outside this
-- file -- by POSTGRES_DB on the bundled dev instance, or by
-- ~/repos/postgres/scripts/create-app-db.sh on the shared one -- so that the
-- service can be pointed at a central Postgres it does not administer.

-- trigram matching, used to catch near-misses and typos in note titles that
-- full-text search alone would drop
create extension if not exists pg_trgm;

-- Lets a GIN index lead with a plain bigint column. Every query here is scoped
-- to one user, so the user filter belongs inside the text and tag indexes
-- rather than being rechecked on the heap after they match.
create extension if not exists btree_gin;

-- Search uses the `<%` (word similarity) operator so that a typo in one word of
-- a longer title still matches; `%` compares whole strings and misses those.
-- `<%` reads its cutoff from this GUC, whose default of 0.6 is too strict for
-- short queries, so it is pinned on the database rather than left to the
-- server's config. Setting it on the database (instead of per-session) keeps
-- the value deterministic for every connection and still lets `<%` use
-- note_title_trgm.
--
-- Done through dynamic SQL because `alter database` needs a literal name and
-- this file must not assume one: the database may be called anything when it
-- is provisioned on a shared Postgres.
do $$
begin
	execute format('alter database %I set pg_trgm.word_similarity_threshold = 0.45', current_database());
end
$$;

create sequence namespace_ids start 101;
create table namespaces (
	namespace_id  bigint primary key default nextval('namespace_ids'),
	-- the authmaster user this namespace belongs to. Namespaces are private to
	-- one tenant, which is also why there is no seeded shared `default` row:
	-- each user's default namespace is created lazily on first use.
	user_id       bigint not null,
	name          text not null,
	description   text not null default '',
	created_time  timestamptz not null default now(),
	-- names are unique per user, not globally: two tenants may each have an
	-- `infra` namespace without seeing each other's
	unique (user_id, name)
);

create sequence note_ids start 101;
create table notes (
	note_id       bigint primary key default nextval('note_ids'),
	-- Denormalized from namespaces rather than reached by joining through one,
	-- so every filter, search and traversal can be scoped to the caller
	-- directly. Kept in step by the service: a note is only ever written into a
	-- namespace the same user owns.
	user_id       bigint not null,
	namespace_id  bigint not null references namespaces(namespace_id) on delete cascade,
	title         text not null,
	body          text not null default '',
	tags          text[] not null default '{}',
	-- free-form provenance so a note can be traced back to whatever wrote it
	-- (machine, agent, session). Not interpreted by the service.
	source        text not null default '',
	-- When the note was written. Immutable, like title and body: a correction
	-- is appended as a row in note_addendums rather than overwriting these, so
	-- the record of what was believed when is never destroyed.
	created_time  timestamptz not null default now(),
	-- When this row last changed. Only tags and the archive flag can change it,
	-- since nothing else about a note is mutable. Kept for debugging, not for
	-- ranking.
	updated_time  timestamptz not null default now(),
	-- When this note's *knowledge* last changed: its creation, or its newest
	-- addendum. Denormalized rather than derived with a max() over addendums on
	-- every read, because it is the default sort key and needs to be indexable.
	-- This is what makes a year-old note corrected yesterday rank as yesterday's
	-- knowledge instead of last year's.
	last_activity_time timestamptz not null default now(),
	-- soft delete. Archived notes are excluded from search unless asked for,
	-- because an agent deleting its own memory is usually a mistake we want to
	-- be able to walk back.
	archived_time timestamptz,
	-- title outranks body outranks tags when ts_rank_cd scores a match.
	-- Punctuation-split copies of title and body are indexed alongside the
	-- originals so dotted/slashed/hyphenated identifiers (like
	-- security.pki.certificates, home-assistant, or internal/notes/search.go)
	-- match their individual English tokens instead of collapsing into single
	-- host/file lexemes.
	-- array_to_tsvector is used for tags rather than to_tsvector over a joined
	-- string because it is the only immutable option, which a generated column
	-- requires. It takes each element as a verbatim lexeme with no stemming or
	-- case folding, so the service lowercases tags on write.
	search        tsvector generated always as (
	                  setweight(to_tsvector('english', title), 'A') ||
	                  setweight(to_tsvector('english', regexp_replace(title, '[./:_-]+', ' ', 'g')), 'A') ||
	                  setweight(to_tsvector('english', body), 'B') ||
	                  setweight(to_tsvector('english', regexp_replace(body, '[./:_-]+', ' ', 'g')), 'B') ||
	                  setweight(array_to_tsvector(tags), 'C')
	              ) stored
);
-- Every index leads with user_id: there is no query in this service that reads
-- notes across users, so a match in another tenant should never be considered.
create index note_search on notes using gin (user_id, search);
create index note_tags on notes using gin (user_id, tags);
create index note_title_trgm on notes using gin (user_id, title gin_trgm_ops);
-- Both browse paths order by last_activity_time, so that is what the indexes
-- carry; updated_time is never a sort key.
create index note_by_namespace on notes (user_id, namespace_id, last_activity_time desc);
-- browse with no namespace filter, which is the default read path
create index note_by_user on notes (user_id, last_activity_time desc);
-- partial indexes for the common non-archived browse paths
create index if not exists note_active_by_user on notes (user_id, last_activity_time desc) where archived_time is null;
create index if not exists note_active_by_namespace on notes (user_id, namespace_id, last_activity_time desc) where archived_time is null;

-- Typed, directed edges between notes. relation values are defined by
-- model.Relation in internal/model/relation.go; they are stored as smallint
-- rather than text so the index stays small and typos can't create a new
-- relation kind by accident.
--
-- There is no user_id here: both endpoints are checked to belong to the caller
-- before an edge is written, so an edge is scoped by the notes it joins.
create table note_edges (
	src_note_id  bigint not null references notes(note_id) on delete cascade,
	dst_note_id  bigint not null references notes(note_id) on delete cascade,
	relation     smallint not null,
	created_time timestamptz not null default now(),
	primary key (src_note_id, dst_note_id, relation),
	check (src_note_id <> dst_note_id)
);
create index edge_by_dst on note_edges (dst_note_id, relation);

-- Corrections and additions to a note, append-only. A note's title and body are
-- immutable, so this is the only way its content grows -- the same shape as
-- taskmaster's addendums, where a task is never edited either.
--
-- The point is chronological: an agent reading a note sees what was believed
-- when it was written and every revision since, each dated, rather than a
-- single mutated blob with no history of how it got that way.
create sequence addendum_ids start 101;
create table note_addendums (
	addendum_id  bigint primary key default nextval('addendum_ids'),
	-- denormalized from the parent note for the same reason notes carry it:
	-- the addendum search retriever below filters on it directly
	user_id      bigint not null,
	note_id      bigint not null references notes(note_id) on delete cascade,
	content      text not null,
	created_time timestamptz not null default now(),
	-- Addendums are searched separately and fused into the same ranking as
	-- notes, because a correction nobody can find is worse than no correction.
	-- A generated column cannot span tables, which is why this is here rather
	-- than folded into notes.search.
	search       tsvector generated always as (
	                 to_tsvector('english', content) ||
	                 to_tsvector('english', regexp_replace(content, '[./:_-]+', ' ', 'g'))
	             ) stored
);
-- reading a note's thread in order
create index addendum_by_note on note_addendums (note_id, created_time);
create index addendum_search on note_addendums using gin (user_id, search);

-- Applying this file to a central Postgres means connecting as a superuser (the
-- extensions above need it), which leaves every object owned by that superuser
-- rather than by the role the service logs in as. Without these grants the
-- service connects successfully and then cannot read or write anything.
--
-- The grantee is the database's owner, looked up rather than named, because
-- this file must not assume what the role is called. On the bundled dev stack
-- the owner is already the superuser and these are no-ops.
do $$
declare
	owner_name text;
begin
	select pg_get_userbyid(datdba) into owner_name
	from pg_database where datname = current_database();

	execute format('grant usage on schema public to %I', owner_name);
	-- truncate included because --restore clears the store before reloading it,
	-- and truncate is a privilege of its own rather than a kind of delete.
	execute format('grant select, insert, update, delete, truncate on all tables in schema public to %I', owner_name);
	-- update as well as usage: --restore calls setval to move a sequence past
	-- the ids it just reloaded, and setval needs update rather than usage.
	execute format('grant usage, select, update on all sequences in schema public to %I', owner_name);
end
$$;
