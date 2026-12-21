-- Reverses 036. The sweeper's queries still run without it, by scanning
-- journal_entries in full.
DROP INDEX IF EXISTS idx_entries_classification_account;
