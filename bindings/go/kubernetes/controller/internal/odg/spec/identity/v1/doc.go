// Package v1 defines the credential consumer identities the Open Delivery Gear service
// and its clients resolve secrets with, and registers them with the credential graph.
//
// A secret of the service is never part of its configuration types: it is a credential
// of credentials.config.ocm.software, found by the identity of what it is for.
//
//	type: credentials.config.ocm.software/v1
//	consumers:
//	  - identity:
//	      type: PostgreSQL/v1
//	      hostname: odg-postgres
//	      port: "5432"
//	      path: odg
//	    credentials:
//	      - type: Credentials/v1
//	        properties:
//	          username: <user>
//	          password: <password>
//
// With [Provider] registered, the credential graph knows the identity types: a
// configured identity may be spelled with or without version (PostgreSQL/v1 or
// PostgreSQL), and lookups use the unversioned type, which is what the functions of
// this package return. Host name, port and path of an identity all take part in
// matching; a configured identity without a path matches every path.
package v1
