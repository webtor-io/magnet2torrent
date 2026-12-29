package main

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	pp "github.com/anacrolix/torrent/peer_protocol"
	pb "github.com/webtor-io/magnet2torrent/proto"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The torrent client reads a peer's messages in a goroutine of its own, where a
// panic ends the process: the recovery in Magnet2Torrent does not cover it. A
// peer can send v2 hash messages while the metadata is still being fetched; this
// checks the pinned torrent fork closes that connection and lives on.
func TestHashMessagesBeforeMetadata(t *testing.T) {
	for _, msg := range []pp.Message{
		{Type: pp.HashRequest, Length: 1},
		{Type: pp.Hashes, Length: 1, Hashes: make([][32]byte, 1)},
	} {
		t.Run(msg.Type.String(), func(t *testing.T) {
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			closed := make(chan error, 1)
			go func() {
				defer cancel()
				closed <- sendToFirstPlaintextPeer(l, msg.MustMarshalBinary())
			}()
			_, err = newServer(nil).Magnet2Torrent(ctx, &pb.Magnet2TorrentRequest{
				Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20) + "&x.pe=" + l.Addr().String(),
			})
			if c := status.Code(err); c != codes.Canceled {
				t.Errorf("code %v (%v), want Canceled", c, err)
			}
			l.Close()
			if err := <-closed; err != nil {
				t.Error(err)
			}
		})
	}
}

// sendToFirstPlaintextPeer completes a BitTorrent handshake with the first peer
// that starts a plaintext one (the client tries an encrypted one first), sends b
// and returns nil once the peer has closed the connection.
func sendToFirstPlaintextPeer(l net.Listener, b []byte) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		hs := make([]byte, 68)
		if _, err := io.ReadFull(c, hs); err != nil {
			return err
		}
		if !strings.HasPrefix(string(hs), pp.Protocol) {
			c.Close()
			continue
		}
		hs[67]++ // a peer id of our own, the infohash and the extension bits as received
		if _, err := c.Write(append(hs, b...)); err != nil {
			return err
		}
		// EOF or a reset, as the peer closes with bytes of ours unread or not.
		if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		return nil
	}
}
