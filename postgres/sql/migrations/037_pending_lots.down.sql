-- Reverses 037. Drains already posted keep their 'pending_journal_uid'
-- metadata (journals are immutable); without the function the sweeper code
-- of the previous release ignores it and charges every drain oldest-first.
DROP FUNCTION IF EXISTS ledger_pending_lots(bigint, bigint, bigint);
