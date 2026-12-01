package mock

// OrganizationHost is the address an organization's mock MCP server is
// reached at. muster sends the calls for a server outside its namespace
// through its guarded outbound transport, which never reaches loopback: the
// harness lists this RFC 1918 address as a private host and tunnels it to the
// mock on loopback through its CONNECT proxy (testing's organizationEgress).
// The mocks accept it as a Host besides loopback.
const OrganizationHost = "10.255.0.1"
