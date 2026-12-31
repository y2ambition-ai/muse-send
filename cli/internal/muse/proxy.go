package muse

import (
	"net/http"
)

var proxy = http.ProxyFromEnvironment
