-- PostgreSQL blocks writes to embedding_jobs until the index transaction commits.
CREATE INDEX embedding_jobs_failure_state ON {{schema}}.embedding_jobs(vector_space_id,failure_code,state,available_at,job_id);
CREATE INDEX embedding_jobs_vector_state_ready ON {{schema}}.embedding_jobs(vector_space_id,state,available_at,job_id);
