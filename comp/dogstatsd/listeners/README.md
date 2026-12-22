## package `listeners`

This package handles the network transmission for statsd protocols and returns
packets to be processed by the `dogstatsd` package.

### Packet

`Packet` is a statsd packet that might contain several statsd messages in it's
`Contents` field. If origin detection is supported and enabled, the `Origin`
field will hold the container id ready for tag resolution. If not, the field holds
an empty `string`.

### StatsdListener

`StatsdListener` is the common interface, currently implemented by:

- `UDPListener`: handles the historical UDP protocol,
- `UDSDatagramListener`: handles the host-local UDS protocol with optional origin detection,
see [the doc](https://docs.datadoghq.com/fr/developers/dogstatsd/unix_socket/) for more info.
- `UDSStreamListener`: handles the host-local UDS protocol with optional origin detection, using a stream based protocol.

### Inheriting the UDP socket

`UDPListener` can use a UDP socket that its parent process already bound, instead of binding `dogstatsd_port` itself.
The parent process keeps the socket open and passes its file descriptor number in `DD_DOGSTATSD_UDP_RECEIVER_FD`. While
the Agent restarts, the kernel queues packets in the socket receive buffer, and the next Agent process reads them. The
parent process should set `SO_RCVBUF` large enough for the packets received during a restart. If the descriptor can't be
used, the listener logs an error and binds the configured address.

### Origin Detection is Linux only

As our client implementations rely on Unix Credentials being added automatically
by the Linux kernel, this feature is Linux only for now. If needed, server and
client side could be updated and tested with other unices.
