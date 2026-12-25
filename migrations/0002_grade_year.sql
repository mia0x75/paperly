-- Zero means unknown until the in-transaction backfill completes.
ALTER TABLE kids ADD COLUMN grade_year INTEGER NOT NULL DEFAULT 0;

INSERT INTO migrations (version, name, display_tag)
VALUES (2, '0002_grade_year.sql', 'v1.1.0');
