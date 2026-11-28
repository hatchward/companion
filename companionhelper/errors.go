package companionhelper

import "fmt"

// wrapf annotates err with a formatted context, keeping the chain for
// errors.Is and errors.As. A nil err stays nil so callers can wrap
// unconditionally.
func wrapf(err error, format string, a ...any) error {
	if err == nil {
		return nil
	}
	args := make([]any, len(a), len(a)+1)
	copy(args, a)
	return fmt.Errorf(format+": %w", append(args, err)...)
}
