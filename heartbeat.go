package t1k

import (
	"errors"
	"io"

	"github.com/chaitin/t1k-go/t1k"
)

func DoHeartbeat(s io.ReadWriter) error {
	if s == nil {
		return errors.New("socket closed")
	}
	h := t1k.MakeHeader(t1k.MASK_FIRST|t1k.MASK_LAST, 0)
	_, err := s.Write(h.Serialize())
	if err != nil {
		return err
	}
	_, err = readResult(s, false)
	return err
}
