// Package api hosts Orbit's versioned public Management API: huma operations
// with a generated OpenAPI 3.1 document, problem+json errors,
// pagination, optimistic concurrency and shared HTTP middleware.
package api

// Version is the API version segment.
const Version = "v1"

// Prefix is the mount point of the API.
const Prefix = "/api/" + Version
