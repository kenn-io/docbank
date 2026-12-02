-- PostgreSQL blocks writes to embedding_jobs until the index transaction commits.
CREATE INDEX embedding_jobs_failure_state ON {{schema}}.embedding_jobs(failure_code,state,available_at,job_id);
