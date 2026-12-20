package certs

import "crypto/tls"

func WithALPN(tlsConfig *tls.Config, protocol string) *tls.Config {
	if tlsConfig == nil {
		return nil
	}
	scoped := tlsConfig.Clone()
	scoped.NextProtos = []string{protocol}
	return scoped
}
