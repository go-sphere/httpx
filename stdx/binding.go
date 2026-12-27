package stdx

import (
	"errors"
	"net/textproto"
	"reflect"

	"github.com/go-sphere/httpx/internal/form"
)

func checkBindTarget(dst any) error {
	v := reflect.ValueOf(dst)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return errors.New("stdx: bind target must be a non-nil pointer")
	}
	return nil
}

// One decoder per source, each reading its own struct tag, so a DTO can carry
// `query`, `form`, `uri` and `header` tags side by side — the shape generated
// handlers bind.
var (
	queryDecoder  = form.NewDecoder("query", nil)
	formDecoder   = form.NewDecoder("form", nil)
	uriDecoder    = form.NewDecoder("uri", nil)
	headerDecoder = form.NewDecoder("header", textproto.CanonicalMIMEHeaderKey)
)
