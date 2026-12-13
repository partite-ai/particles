package credentials

import "github.com/partite-ai/watigo/component"

// Tests check a result's err case as an error: these turn a
// component.Result back into (T, error), nil if ok.

func res0[T any, E error](r component.Result[T, E]) error {
	if !r.IsErr {
		return nil
	}
	return r.Err
}

func res1[T any, E error](r component.Result[T, E]) (T, error) {
	return r.Ok, res0(r)
}
