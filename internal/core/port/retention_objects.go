package port

import "context"

// RetentionObjects deletes the objects of a Tender the retention purge removes (LLD §19.2 steps 3 and 4). Deleting
// an absent object counts as done.
type RetentionObjects interface {
	// DeleteDocumentObject removes every version of the key from the document bucket.
	DeleteDocumentObject(ctx context.Context, key string) error
	// DeleteSealedObject removes every version of the key from the artifact bucket whose object lock has ended. The
	// object stays, and kept is true, while a version is still locked.
	DeleteSealedObject(ctx context.Context, key string) (kept bool, err error)
}
