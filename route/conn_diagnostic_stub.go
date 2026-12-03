//go:build !with_quic

package route

func isRemoteGracefulStreamClose(error) bool { return false }
