package interfaces

import (
	. "github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/sparrow/go/status"
)

// Short names for the core status codes the definitions list.
const (
	invalid      = status.InvalidArgument
	notFound     = status.NotFound
	exists       = status.AlreadyExists
	denied       = status.PermissionDenied
	exhausted    = status.ResourceExhausted
	precondition = status.FailedPrecondition
	aborted      = status.Aborted
	outOfRange   = status.OutOfRange
	unavailable  = status.Unavailable
	dataLoss     = status.DataLoss
)

// Method options used everywhere.
var (
	idem   = Idempotent()
	manage = Managed()
)

// errs is Errors with a shorter name.
func errs(codes ...status.Code) MethodOption { return Errors(codes...) }

// Paging: every list that can grow takes these two fields last, and
// answers its items with next.
var (
	pageLimit = O("limit", Uint, "At most this many items. The callee may give fewer, and caps it.")
	pageAfter = O("after", Cursor, "Go on after this position, from next of the previous page.")
	pageNext  = O("next", Cursor, "Where the next page starts. Absent on the last page.")
)
