-- name: ListBalanceHistory :many
-- One change per UTC day and classification. Fold earlier changes into the
-- opening balance without counting them as flows on the first requested day.
WITH flows AS (
    SELECT (je.effective_at AT TIME ZONE 'UTC')::date AS day, je.classification_id,
           SUM(GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0::numeric)) AS inflow,
           SUM(GREATEST(-ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0::numeric)) AS outflow
    FROM journal_entries je
    JOIN classifications c ON c.id = je.classification_id
    WHERE je.account_holder = sqlc.arg(holder)::bigint
      AND je.currency_id = sqlc.arg(currency_id)::bigint
      AND (sqlc.arg(classification_id)::bigint = 0 OR je.classification_id = sqlc.arg(classification_id)::bigint)
      AND je.effective_at < ((sqlc.arg(until_date)::date + 1)::timestamp AT TIME ZONE 'UTC')
    GROUP BY 1, 2
),
changes AS (
    SELECT f.day, f.classification_id, f.inflow, f.outflow,
           f.inflow - f.outflow AS delta, false AS stored
    FROM flows f
    UNION ALL
    -- Sparse snapshots before the first retained posting supply an opening
    -- position. From that posting on, only the journal moves the balance.
    -- A snapshot may have been written after a posting it never observed.
    SELECT bs.snapshot_date, bs.classification_id, 0::numeric, 0::numeric,
           CASE WHEN first_flow.day IS NULL OR bs.snapshot_date < first_flow.day
                THEN bs.balance - LAG(bs.balance, 1, 0::numeric)
                    OVER (PARTITION BY bs.classification_id ORDER BY bs.snapshot_date)
                ELSE 0::numeric END, true
    FROM balance_snapshots bs
    LEFT JOIN (SELECT classification_id, MIN(day) AS day FROM flows GROUP BY classification_id) first_flow
      ON first_flow.classification_id = bs.classification_id
    WHERE bs.account_holder = sqlc.arg(holder)::bigint
      AND bs.currency_id = sqlc.arg(currency_id)::bigint
      AND (sqlc.arg(classification_id)::bigint = 0 OR bs.classification_id = sqlc.arg(classification_id)::bigint)
      AND bs.snapshot_date <= sqlc.arg(until_date)::date
),
daily AS (
    SELECT GREATEST(ch.day, sqlc.arg(from_date)::date) AS day, ch.classification_id,
           SUM(ch.delta) AS delta,
           SUM(CASE WHEN ch.day >= sqlc.arg(from_date)::date THEN ch.inflow ELSE 0 END) AS inflow,
           SUM(CASE WHEN ch.day >= sqlc.arg(from_date)::date THEN ch.outflow ELSE 0 END) AS outflow,
           BOOL_OR(ch.stored AND ch.day >= sqlc.arg(from_date)::date) AS stored
    FROM changes ch
    GROUP BY 1, 2
)
SELECT d.day::date AS day, d.classification_id::bigint AS classification_id,
       SUM(d.delta) OVER (PARTITION BY d.classification_id ORDER BY d.day)::numeric AS balance,
       d.delta::numeric AS delta, d.inflow::numeric AS inflow, d.outflow::numeric AS outflow,
       d.stored::boolean AS stored
FROM daily d
ORDER BY d.day, d.classification_id;
