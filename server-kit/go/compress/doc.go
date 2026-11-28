// Package compress encodes and decodes payloads with gzip, zstd, brotli, and
// deflate. It hides codec selection and arena use. The limited decode functions
// cap the decoded size, which stops decompression bombs.
package compress
