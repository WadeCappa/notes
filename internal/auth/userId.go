package auth

// UserId identifies a tenant. It is authmaster's user id, not something this
// service assigns, so the same id means the same person across every service
// on the network.
type UserId uint64
