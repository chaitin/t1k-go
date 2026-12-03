package detection

import (
	"bytes"
	"io"
	"io/ioutil"
)

// replayBody keeps ownership of the original stream with the HTTP caller.
// The independent reader returned to the detector must not close that stream.
type replayBody struct {
	io.Reader
	io.Closer
}

func readBody(body io.ReadCloser, maxSize uint32) ([]byte, io.ReadCloser, error) {
	if body == nil {
		return nil, nil, nil
	}
	var input io.Reader = body
	if maxSize > 0 {
		input = io.LimitReader(body, int64(maxSize))
	}
	data, err := ioutil.ReadAll(input)
	var reader io.Reader = bytes.NewReader(data)
	if maxSize > 0 || err != nil {
		// Preserve the unread suffix after bounded detection or a read error.
		reader = io.MultiReader(reader, body)
	}
	return data, &replayBody{Reader: reader, Closer: body}, err
}
