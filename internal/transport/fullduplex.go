package transport

import "net/http"

// FullDuplex must be called by every HTTP proxy handler before it writes the
// response. By default the HTTP/1 server drains and closes the request body
// as soon as the response headers go out. If the proxy's outgoing request is
// still finishing its body copy at that moment, the copy fails with
// http.ErrBodyReadAfterClose and http.Transport closes the upstream
// connection, which truncates the response the client is reading (seen as
// "unexpected EOF" on streamed exec).
//
// Writers that cannot switch (HTTP/2 is always full duplex) are left alone.
func FullDuplex(w http.ResponseWriter) {
	_ = http.NewResponseController(w).EnableFullDuplex()
}
