-- Reverse 037: the functions follow the caller's time zone again. Bounds that
-- 037 moved to UTC midnight stay there; they are valid for either version.
ALTER FUNCTION ledger_create_monthly_partition(text, date, date) RESET TimeZone;
ALTER FUNCTION ledger_rebalance_default_partition(date, date)    RESET TimeZone;
