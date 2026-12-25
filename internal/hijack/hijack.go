// Package hijack lets fasthttpadaptor reach a part of RequestCtx.Hijack that
// isn't public.
package hijack

// TakeDeadlines clears the deadlines of the connection of ctx, which must be
// a *fasthttp.RequestCtx that Hijack was called on, and has the server leave
// them alone from then on. If they can't be cleared, the server still clears
// them when it hands the connection over.
//
// It is set by the fasthttp package.
var TakeDeadlines func(ctx any)
