package sealing

// Metadata keys of a sealed object, written beside the wrapped data key and read back by the
// reconcilers and the durability job (§7.4.13 step 14, §7.4.15 step 14).
const (
	metaWrappedKey   = "wrapped-data-key"
	metaTender       = "tender-id"
	metaApprover     = "approver"
	metaRoles        = "approver-roles"
	metaDepartments  = "approver-departments"
	metaTask         = "task-id"
	metaAuthTime     = "auth-time"
	metaSignature    = "signature-image-hash"
	metaDepartment   = "department"
	metaKeyVersion   = "key-version"
	metaSealedHash   = "sealed-hash"
	metaStoredHash   = "stored-hash"
	metaSealedAt     = "sealed-at"
	metaEmbeddedHash = "embedded-file-hash"
)
