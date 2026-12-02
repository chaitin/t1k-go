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

func readBody(body io.ReadCloser) ([]byte, io.ReadCloser, error) {
	if body == nil {
		return nil, nil, nil
	}
	data, err := ioutil.ReadAll(body)
	var reader io.Reader = bytes.NewReader(data)
	if err != nil {
		// Preserve even a partially consumed body when detection fails open.
		reader = io.MultiReader(reader, body)
	}
	return data, &replayBody{Reader: reader, Closer: body}, err
}
