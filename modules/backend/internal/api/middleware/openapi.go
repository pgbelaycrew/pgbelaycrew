// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	legacyrouter "github.com/getkin/kin-openapi/routers/legacy"

	"github.com/pgbelaycrew/console/internal/api/apierr"
)

// bodyCtxKey keys the request body bytes read once by the OpenAPI validator
// so downstream middleware (idempotency) can reuse them instead of issuing a
// second io.ReadAll. [E10]
type bodyCtxKey struct{}

// withRequestBody stashes the already-read request body bytes in the context.
func withRequestBody(ctx context.Context, body []byte) context.Context {
	return context.WithValue(ctx, bodyCtxKey{}, body)
}

// requestBodyFromContext returns the body bytes stashed by the OpenAPI
// validator, if any. ok is false when no upstream middleware read the body
// (e.g. the validator bypassed the route), so the caller must fall back to
// reading r.Body itself.
func requestBodyFromContext(ctx context.Context) (body []byte, ok bool) {
	b, ok := ctx.Value(bodyCtxKey{}).([]byte)
	return b, ok
}

// OpenAPIValidator validates incoming requests against the contract.
//
// Behavior:
//   - In strict mode, requests for routes not declared in the spec yield 404.
//   - Otherwise, undeclared routes are passed through (chi will 404 if no
//     handler matched). Validation errors produce a 422 with field detail.
type OpenAPIValidator struct {
	router routers.Router
	strict bool
}

// LoadOpenAPI parses the spec from disk. Pass an absolute path.
func LoadOpenAPI(specPath string, strict bool) (*OpenAPIValidator, error) {
	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = true
	doc, err := loader.LoadFromFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("load openapi: %w", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		return nil, fmt.Errorf("validate openapi: %w", err)
	}
	router, err := legacyrouter.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("router: %w", err)
	}
	return &OpenAPIValidator{router: router, strict: strict}, nil
}

// Middleware returns the chi/http middleware function.
func (v *OpenAPIValidator) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isOpenAPIBypassed(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}

			route, pathParams, err := v.router.FindRoute(r)
			if err != nil {
				if v.strict {
					apierr.Write(w, apierr.NotFound("route not declared in OpenAPI"))
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			// [E10] Read the body exactly once here and share it with
			// downstream middleware (idempotency) via the context, so the
			// body isn't io.ReadAll'd up to 3× per keyed POST. The body is
			// already wrapped by MaxBodyBytes' http.MaxBytesReader; a
			// read error means the client exceeded the cap, so return 413
			// rather than silently treating it as an empty body.
			var bodyBytes []byte
			if r.Body != nil {
				var err error
				bodyBytes, err = io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil {
					var maxErr *http.MaxBytesError
					if errors.As(err, &maxErr) {
						apierr.Write(w, &apierr.Problem{
							Type:   "https://pgbelaycrew.io/errors/payload-too-large",
							Title:  "Payload Too Large",
							Status: http.StatusRequestEntityTooLarge,
							Detail: "request body exceeds the size limit",
						})
						return
					}
					apierr.Write(w, apierr.BadRequest("could not read request body"))
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				r = r.WithContext(withRequestBody(r.Context(), bodyBytes))
			}

			input := &openapi3filter.RequestValidationInput{
				Request:    r,
				PathParams: pathParams,
				Route:      route,
				Options: &openapi3filter.Options{
					AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
				},
			}
			if err := openapi3filter.ValidateRequest(context.Background(), input); err != nil {
				apierr.Write(w, mapOpenAPIError(err))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			next.ServeHTTP(w, r)
		})
	}
}

func mapOpenAPIError(err error) *apierr.Problem {
	var reqErr *openapi3filter.RequestError
	if errors.As(err, &reqErr) {
		fields := []apierr.FieldError{{
			Pointer: parameterPointer(reqErr),
			Code:    "invalid",
			Detail:  reqErr.Reason,
		}}
		return apierr.UnprocessableEntity(reqErr.Error(), fields...)
	}
	var secErr *openapi3filter.SecurityRequirementsError
	if errors.As(err, &secErr) {
		return apierr.Unauthorized("missing security requirements")
	}
	return apierr.BadRequest(err.Error())
}

func parameterPointer(e *openapi3filter.RequestError) string {
	if e.Parameter != nil {
		return "/" + e.Parameter.In + "/" + e.Parameter.Name
	}
	return ""
}
