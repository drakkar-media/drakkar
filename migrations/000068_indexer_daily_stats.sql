-- Per-indexer, per-day grab and content-failure counts, recorded when they
-- happen (grab_history loses its candidate link when old candidates are
-- pruned, so outcomes cannot be reconstructed later).
create table if not exists indexer_daily_stats (
    indexer_name text not null,
    day date not null default current_date,
    grabs integer not null default 0,
    failures integer not null default 0,
    primary key (indexer_name, day)
);
