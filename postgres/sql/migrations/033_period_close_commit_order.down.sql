-- Reverses 033. Going down restores the created_at default and index the
-- previous release ordered by; that release's queries pick the active close
-- line by transaction start time again (the F2 defect included).
CREATE INDEX IF NOT EXISTS idx_period_closes_created ON period_closes (created_at DESC);

ALTER TABLE period_closes ALTER COLUMN created_at SET DEFAULT now();
