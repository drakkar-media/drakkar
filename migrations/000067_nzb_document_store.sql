-- Single-copy NZB storage: each release's complete NZB lives in
-- nzb_documents.store (nzbstore DKNZ format, already zstd-compressed, so
-- TOAST compression is disabled for it). nzb_files rows point at their file
-- in the store; first/last message-IDs stay inline for the cheap
-- reachability checks that must not decode whole stores.
alter table nzb_documents add column if not exists store bytea;
alter table nzb_documents alter column store set storage external;

alter table nzb_files
    add column if not exists store_file_index integer,
    add column if not exists first_message_id text not null default '',
    add column if not exists last_message_id text not null default '';

update nzb_files
set first_message_id = message_ids[1],
    last_message_id = message_ids[array_length(message_ids, 1)]
where first_message_id = ''
  and coalesce(array_length(message_ids, 1), 0) > 0;
