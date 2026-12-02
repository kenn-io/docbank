package blob

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContentDigest(t *testing.T) {
	d := NewContentDigest()
	_, err := d.Write([]byte("a"))
	require.NoError(t, err)
	_, err = d.Write([]byte("bc"))
	require.NoError(t, err)
	require.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", d.SHA256())
	require.Equal(t, "900150983cd24fb0d6963f7d28e17f72", d.MD5())

	sha := NewSHA256Digest()
	_, err = sha.Write([]byte("abc"))
	require.NoError(t, err)
	require.Equal(t, d.SHA256(), sha.SHA256())
	md5 := NewMD5Digest()
	_, err = md5.Write([]byte("abc"))
	require.NoError(t, err)
	require.Equal(t, d.MD5(), md5.MD5())
	require.Equal(t, d.MD5(), md5Bytes([]byte("abc")))
}
