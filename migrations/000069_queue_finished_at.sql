-- History ordering: updated_at moves whenever maintenance rewrites a finished
-- row, so it cannot say when a download actually finished. finished_at is
-- set only when a row enters a terminal state.
alter table queue_items add column if not exists finished_at timestamptz;

create or replace function queue_items_set_finished_at() returns trigger
language plpgsql as $$
begin
  if new.state in ('available', 'degraded', 'failed') then
    if tg_op = 'INSERT' or old.state is distinct from new.state then
      new.finished_at := now();
    end if;
  else
    new.finished_at := null;
  end if;
  return new;
end;
$$;

drop trigger if exists queue_items_finished_at on queue_items;
create trigger queue_items_finished_at
  before insert or update of state on queue_items
  for each row execute function queue_items_set_finished_at();

-- Best-effort backfill: the latest grab for the item is the closest record of
-- when it completed; otherwise fall back to updated_at.
update queue_items q
set finished_at = coalesce(
  (select max(g.grabbed_at) from grab_history g
    where g.library_item_id = q.library_item_id and g.grabbed_at <= q.updated_at),
  q.updated_at)
where q.state in ('available', 'degraded', 'failed') and q.finished_at is null;

create index if not exists idx_queue_items_finished_at
  on queue_items (finished_at desc nulls last, id desc)
  where state in ('available', 'failed');
