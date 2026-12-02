use std::collections::HashMap;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};

use tokio::io::{AsyncRead, AsyncWrite, DuplexStream, ReadBuf};
use tokio::net::TcpStream;
use tokio::sync::oneshot;

/// Routes incoming Wi-Fi bandwidth-upgrade TCP connections (accepted by
/// `TcpServer` on the shared Quick Share port, e.g. 45333) to the in-flight
/// BLE session waiting for them, matching on the peer's `endpoint_id` from
/// its plaintext `CLIENT_INTRODUCTION` frame.
#[derive(Clone, Debug, Default)]
pub struct BwuRouter {
    inner: Arc<Mutex<BwuRouterInner>>,
}

#[derive(Debug, Default)]
struct BwuRouterInner {
    tcp_port: u16,
    next_token: u64,
    waiters: HashMap<String, (u64, oneshot::Sender<TcpStream>)>,
    wildcard: Option<(u64, oneshot::Sender<TcpStream>)>,
}

/// Active BWU waiter registration; unregisters automatically if dropped before
/// a connection arrives.
pub struct BwuWaiter {
    router: BwuRouter,
    key: Option<String>,
    token: u64,
    pub rx: oneshot::Receiver<TcpStream>,
}

impl Drop for BwuWaiter {
    fn drop(&mut self) {
        let mut inner = self.router.inner.lock().unwrap();
        match &self.key {
            Some(k) => {
                if inner.waiters.get(k).is_some_and(|(t, _)| *t == self.token) {
                    inner.waiters.remove(k);
                }
            }
            None => {
                if inner.wildcard.as_ref().is_some_and(|(t, _)| *t == self.token) {
                    inner.wildcard = None;
                }
            }
        }
    }
}

impl BwuRouter {
    pub fn new(tcp_port: u16) -> Self {
        Self {
            inner: Arc::new(Mutex::new(BwuRouterInner {
                tcp_port,
                ..Default::default()
            })),
        }
    }

    pub fn tcp_port(&self) -> u16 {
        self.inner.lock().unwrap().tcp_port
    }

    /// Registers a waiter for an incoming BWU TCP socket. Pass the peer's
    /// `endpoint_id` when known, or `None` to match as a wildcard waiter.
    pub fn register(&self, endpoint_id: Option<&str>) -> BwuWaiter {
        let (tx, rx) = oneshot::channel();
        let key = endpoint_id.filter(|s| !s.is_empty()).map(str::to_owned);
        let mut inner = self.inner.lock().unwrap();
        inner.next_token = inner.next_token.wrapping_add(1);
        let token = inner.next_token;
        match &key {
            Some(k) => {
                inner.waiters.insert(k.clone(), (token, tx));
            }
            None => {
                inner.wildcard = Some((token, tx));
            }
        }
        BwuWaiter {
            router: self.clone(),
            key,
            token,
            rx,
        }
    }

    /// Hands `stream` to the matching waiter; returns `Err(stream)` if nobody
    /// is currently waiting for `endpoint_id`.
    pub fn route(&self, endpoint_id: &str, stream: TcpStream) -> Result<(), TcpStream> {
        let tx = {
            let mut inner = self.inner.lock().unwrap();
            inner
                .waiters
                .remove(endpoint_id)
                .map(|(_, tx)| tx)
                .or_else(|| inner.wildcard.take().map(|(_, tx)| tx))
        };
        match tx {
            Some(tx) => tx.send(stream),
            None => Err(stream),
        }
    }
}

/// A stream that can be swapped between the BLE weave channel and a TCP socket,
/// used for the Wi-Fi bandwidth upgrade: the receive handshake reads/writes
/// through this, so migrating the transport (BLE → TCP) keeps all crypto/sequence
/// state intact — only the underlying socket changes.
#[derive(Debug)]
pub enum MigratableStream {
    /// BLE weave data socket (one half of an in-memory duplex).
    Ble(DuplexStream),
    /// BLE L2CAP connection-oriented channel.
    L2cap(bluer::l2cap::Stream),
    /// Wi-Fi-LAN TCP socket (after a bandwidth upgrade).
    Tcp(TcpStream),
}

impl crate::hdl::WifiUpgradable for MigratableStream {
    fn is_low_bandwidth(&self) -> bool {
        // TCP (Wi-Fi) is fast; the BLE variants are slow.
        !matches!(self, MigratableStream::Tcp(_))
    }
    fn upgrade_to_tcp(&mut self, tcp: TcpStream) -> bool {
        *self = MigratableStream::Tcp(tcp);
        true
    }
    fn unsent_bytes(&self) -> Option<usize> {
        match self {
            MigratableStream::Tcp(s) => crate::hdl::outbound::tcp_unsent_bytes(s),
            _ => None,
        }
    }
}

impl AsyncRead for MigratableStream {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        match self.get_mut() {
            MigratableStream::Ble(s) => Pin::new(s).poll_read(cx, buf),
            MigratableStream::L2cap(s) => Pin::new(s).poll_read(cx, buf),
            MigratableStream::Tcp(s) => Pin::new(s).poll_read(cx, buf),
        }
    }
}

impl AsyncWrite for MigratableStream {
    fn poll_write(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        match self.get_mut() {
            MigratableStream::Ble(s) => Pin::new(s).poll_write(cx, buf),
            MigratableStream::L2cap(s) => Pin::new(s).poll_write(cx, buf),
            MigratableStream::Tcp(s) => Pin::new(s).poll_write(cx, buf),
        }
    }

    fn poll_flush(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        match self.get_mut() {
            MigratableStream::Ble(s) => Pin::new(s).poll_flush(cx),
            MigratableStream::L2cap(s) => Pin::new(s).poll_flush(cx),
            MigratableStream::Tcp(s) => Pin::new(s).poll_flush(cx),
        }
    }

    fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        match self.get_mut() {
            MigratableStream::Ble(s) => Pin::new(s).poll_shutdown(cx),
            MigratableStream::L2cap(s) => Pin::new(s).poll_shutdown(cx),
            MigratableStream::Tcp(s) => Pin::new(s).poll_shutdown(cx),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::BwuRouter;
    use tokio::net::{TcpListener, TcpStream};

    #[tokio::test]
    async fn bwu_router_routes_exact_and_wildcard_and_cleans_up_on_drop() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        let router = BwuRouter::new(45333);
        assert_eq!(router.tcp_port(), 45333);

        // Exact match routes to matching waiter and removes it.
        let mut w_exact = router.register(Some("ABCD"));
        let _w_other = router.register(Some("WXYZ"));

        let c1 = TcpStream::connect(addr).await.unwrap();
        let (s1, _) = listener.accept().await.unwrap();
        assert!(router.route("ABCD", s1).is_ok());
        assert!(w_exact.rx.try_recv().is_ok());
        drop(c1);

        // Dropping a waiter removes its registration cleanly.
        let w_drop = router.register(Some("DROP"));
        drop(w_drop);
        let c2 = TcpStream::connect(addr).await.unwrap();
        let (s2, _) = listener.accept().await.unwrap();
        assert!(router.route("DROP", s2).is_err());
        drop(c2);

        // Wildcard matches unknown endpoint IDs.
        let mut w_wild = router.register(None);
        let c3 = TcpStream::connect(addr).await.unwrap();
        let (s3, _) = listener.accept().await.unwrap();
        assert!(router.route("ZZZZ", s3).is_ok());
        assert!(w_wild.rx.try_recv().is_ok());
        drop(c3);
    }
}
