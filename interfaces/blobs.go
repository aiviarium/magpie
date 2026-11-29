package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.blobs@1: files kept by id and hash, sent and read as byte
// streams.
func blobsDef(b *Builder) {
	info := b.Struct(128, "BlobInfo", "A blob.",
		F("id", BlobId, "Its id."),
		F("name", String, "Its file name."),
		F("contentType", String, "Its media type."),
		F("size", Uint, "Its size in bytes."),
		F("sha256", Bytes, "Its SHA-256."),
		F("createdAt", Time, "When it was put."),
		F("createdBy", Principal, "Who put it."))
	put := b.Struct(129, "BlobPut", "A blob to keep.",
		F("name", String, "Its file name."),
		F("contentType", String, "Its media type."),
		O("size", Uint, "Its size, when known, so a blob over the limit is refused before it is sent."),
		O("sha256", Bytes, "Its SHA-256, checked when it has arrived."),
		F("data", ByteStream(), "Its bytes."))
	read := b.Struct(130, "BlobRead", "A blob to read.",
		F("id", BlobId, "The blob."),
		O("offset", Uint, "From this byte."),
		O("length", Uint, "At most this many bytes."))
	data := b.Struct(131, "BlobData", "A blob's bytes.",
		F("info", info, "The blob."),
		F("data", ByteStream(), "The bytes asked for."))
	b.Service(0, "Blobs", "Blobs.").
		Method(0, "put", put, info, "Keeps a blob from a byte stream.", errs(invalid, exhausted, dataLoss)).
		Method(1, "get", BlobId, info, "What a blob is: its size, type and hash.", idem, errs(notFound)).
		Method(2, "read", read, data, "A blob's bytes as a byte stream.", idem, errs(notFound, outOfRange)).
		Method(3, "delete", BlobId, Unit, "Deletes a blob the caller put.", idem, errs(denied))
}
