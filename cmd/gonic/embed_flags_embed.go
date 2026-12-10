//go:build embed

package main

import "flag"

func registerEmbedFlag() *string {
	return flag.String("embed-model", "", "path to Discogs-EffNet ONNX model for audio embeddings (optional)")
}
