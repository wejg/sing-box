//go:build with_quic

package route

import (
	"errors"

	"github.com/sagernet/quic-go"
)

func isRemoteGracefulStreamClose(err error) bool {
	var streamError *quic.StreamError
	return errors.As(err, &streamError) && streamError.Remote && streamError.ErrorCode == 0
}
