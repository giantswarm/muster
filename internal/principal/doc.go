// Package principal is the organization principal: the identity an
// organization's triggers and runs act as when no person calls them.
//
// Each organization that opts in has a confidential client of muster's Dex
// with the client_credentials grant. Its own ID token (sub naming the client,
// aud naming it) is accepted as a muster bearer for that organization only:
// the request runs as "client:<client ID>", sees the MCP servers of the
// organization's namespace and no other, and every call it makes, a
// workflow's steps included, is bounded by the toolset muster's
// configuration binds to it. A token of a client no organization names is
// refused, and so is a token the principal's client obtained for a person:
// a client's own token never passes as a person.
//
// The principal is a machine subject. It never signs in and is never filed as
// a login, so muster forwards or exchanges no token for it, and the aggregator
// refuses it every server and tool that needs a person.
//
// For muster's own work in an organization (a trigger's poll, a run's step),
// ActAs gives the context to dispatch in as the principal. It obtains the
// principal's token at Dex with the client Secret, read in the
// organization's namespace, and renews it before it expires; no person's
// token is stored for that work.
//
// The Registry implements api.OrganizationPrincipalHandler and is registered
// with api.RegisterOrganizationPrincipals; other packages reach it only
// through the api package.
package principal
