package audithistory

// MaxAuditEvidenceScopes bounds caller-supplied prefix work independently of
// the HTTP body limit. Enrollment enforces the same limit so every valid vault
// can produce a terminal evidence bundle.
const MaxAuditEvidenceScopes = 1000
