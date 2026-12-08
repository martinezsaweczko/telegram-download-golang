// Package telegram adapts gotd/td to the ports of internal/service. It is
// the only package that imports gotd: gotd is v0 and breaks its API often,
// so none of its types appear in this package's exported API.
//
// Client owns the MTProto client and its lifecycle. Every request goes
// through gotd/contrib's flood wait Waiter, which wraps the client's whole
// lifetime; metadata requests also go through a rate limiter, file requests
// never do. Client implements service.TelegramAuth (the login operations,
// with Telegram errors mapped to the service's typed errors) and
// service.TelegramConnection (connection state, frozen account, flood wait
// and lost authorization) and service.TelegramFiles (fresh message fetch,
// content protection checks and verified downloads through FileDC).
package telegram
