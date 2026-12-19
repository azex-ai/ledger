-- name: GetBalanceTrendGapFill :many
-- Collapse entries and snapshots to UTC days before joining them. A whole
-- currency can have several classifications with different normal sides.
-- Earlier activity seeds the opening balance even when the window starts
-- between snapshots. Each journal entry is visited once, not once per day.
WITH daily_flows AS (
    SELECT (je.effective_at AT TIME ZONE 'UTC')::date AS day,
           SUM(GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0::numeric)) AS inflow,
           SUM(GREATEST(-ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0::numeric)) AS outflow,
           MAX(je.created_at) AS written_at
    FROM journal_entries je
    JOIN classifications c ON c.id = je.classification_id
    WHERE je.account_holder = sqlc.arg(holder)::bigint
      AND je.currency_id = sqlc.arg(currency_id)::bigint
      AND (sqlc.arg(classification_id)::bigint = 0 OR je.classification_id = sqlc.arg(classification_id)::bigint)
      AND je.effective_at < ((sqlc.arg(until_date)::date + 1)::timestamp AT TIME ZONE 'UTC')
    GROUP BY 1
),
snapshots AS (
    SELECT bs.snapshot_date AS day, SUM(bs.balance) AS balance, MIN(bs.created_at) AS taken_at
    FROM balance_snapshots bs
    WHERE bs.account_holder = sqlc.arg(holder)::bigint
      AND bs.currency_id = sqlc.arg(currency_id)::bigint
      AND (sqlc.arg(classification_id)::bigint = 0 OR bs.classification_id = sqlc.arg(classification_id)::bigint)
      AND bs.snapshot_date <= sqlc.arg(until_date)::date
    GROUP BY bs.snapshot_date
),
days AS (
    SELECT d::date AS day
    FROM generate_series(sqlc.arg(from_date)::date::timestamp,
                         sqlc.arg(until_date)::date::timestamp, interval '1 day') d
    UNION SELECT day FROM daily_flows
    UNION SELECT day FROM snapshots
),
daily AS (
    SELECT d.day,
           COALESCE(f.inflow, 0::numeric) AS inflow,
           COALESCE(f.outflow, 0::numeric) AS outflow,
           -- A backdated posting invalidates every older snapshot from
           -- its business date onwards, including the opening balance.
           CASE WHEN s.taken_at >= COALESCE(MAX(f.written_at) OVER (ORDER BY d.day), '-infinity'::timestamptz)
                THEN s.balance END AS closing
    FROM days d
    LEFT JOIN daily_flows f ON f.day = d.day
    LEFT JOIN snapshots s ON s.day = d.day
),
periods AS (
    SELECT *, COUNT(closing) OVER (ORDER BY day) AS period
    FROM daily
),
balances AS (
    -- A fresh snapshot already includes that day's flows. Start there
    -- and apply each subsequent day's net movement exactly once.
    SELECT day, inflow, outflow,
           SUM(COALESCE(closing, inflow - outflow)) OVER (PARTITION BY period ORDER BY day) AS balance
    FROM periods
)
SELECT day, balance::numeric AS balance, inflow::numeric AS inflow, outflow::numeric AS outflow
FROM balances
WHERE day >= sqlc.arg(from_date)::date
ORDER BY day;
