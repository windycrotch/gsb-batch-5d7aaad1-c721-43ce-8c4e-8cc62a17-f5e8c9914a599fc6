//go:build !cgo || h264_noffmpeg

package h264

import (
	"errors"
	"image"
)

// ErrCgoUnavailable is returned when the H264 decoder is built without the
// ffmpeg libraries. Thumbnail decoding is unavailable in that build.
var ErrCgoUnavailable = errors.New("h264: decoder unavailable in this build (ffmpeg support disabled)")

type H264Decoder struct{}

func NewH264Decoder() (*H264Decoder, error) {
	return nil, ErrCgoUnavailable
}

func (d *H264Decoder) Close() {}

func (d *H264Decoder) Decode(nalu []byte) (image.Image, error) {
	return nil, ErrCgoUnavailable
}
