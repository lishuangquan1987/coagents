package driverinstall

import (
	crand "crypto/rand"
	"io"
)

func randReader() io.Reader { return crand.Reader }
