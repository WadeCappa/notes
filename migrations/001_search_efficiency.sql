-- Idempotent live-DB migration for search efficiency and punctuation-split
-- identifier indexing on PostgreSQL 17. Safe to run repeatedly and safe to run
-- inside a caller-managed transaction.

do $$
declare
	notes_search_expr text;
	addendum_search_expr text;
begin
	select pg_get_expr(d.adbin, d.adrelid)
	  into notes_search_expr
	  from pg_attribute a
	  join pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum
	 where a.attrelid = 'notes'::regclass
	   and a.attname = 'search'
	   and not a.attisdropped;

	if notes_search_expr is null or position('regexp_replace' in notes_search_expr) = 0 then
		drop index if exists note_search;
		alter table notes drop column if exists search;
		alter table notes add column search tsvector generated always as (
			setweight(to_tsvector('english', title), 'A') ||
			setweight(to_tsvector('english', regexp_replace(title, '[./:_-]+', ' ', 'g')), 'A') ||
			setweight(to_tsvector('english', body), 'B') ||
			setweight(to_tsvector('english', regexp_replace(body, '[./:_-]+', ' ', 'g')), 'B') ||
			setweight(array_to_tsvector(tags), 'C')
		) stored;
		create index note_search on notes using gin (user_id, search);
	else
		create index if not exists note_search on notes using gin (user_id, search);
	end if;

	select pg_get_expr(d.adbin, d.adrelid)
	  into addendum_search_expr
	  from pg_attribute a
	  join pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum
	 where a.attrelid = 'note_addendums'::regclass
	   and a.attname = 'search'
	   and not a.attisdropped;

	if addendum_search_expr is null or position('regexp_replace' in addendum_search_expr) = 0 then
		drop index if exists addendum_search;
		alter table note_addendums drop column if exists search;
		alter table note_addendums add column search tsvector generated always as (
			to_tsvector('english', content) ||
			to_tsvector('english', regexp_replace(content, '[./:_-]+', ' ', 'g'))
		) stored;
		create index addendum_search on note_addendums using gin (user_id, search);
	else
		create index if not exists addendum_search on note_addendums using gin (user_id, search);
	end if;
end
$$;

create index if not exists note_active_by_user on notes (user_id, last_activity_time desc) where archived_time is null;
create index if not exists note_active_by_namespace on notes (user_id, namespace_id, last_activity_time desc) where archived_time is null;

do $$
declare
	owner_name text;
begin
	select pg_get_userbyid(datdba) into owner_name
	from pg_database where datname = current_database();

	execute format('grant usage on schema public to %I', owner_name);
	execute format('grant select, insert, update, delete, truncate on all tables in schema public to %I', owner_name);
	execute format('grant usage, select, update on all sequences in schema public to %I', owner_name);
end
$$;

analyze notes;
analyze note_addendums;
analyze note_edges;
