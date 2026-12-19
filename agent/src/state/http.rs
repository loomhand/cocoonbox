use std::path::Path;
use std::time::Duration;

use bytes::Bytes;

use super::StateEngine;
use crate::pb;

const ATTEMPTS: u32 = 3;
const RETRY_BASE: Duration = Duration::from_millis(500);

impl StateEngine {
    pub(super) async fn put(&self, put: &pb::PresignedPut, path: &Path) -> Result<(), String> {
        let body = Bytes::from(
            tokio::fs::read(path)
                .await
                .map_err(|e| format!("read {}: {e}", path.display()))?,
        );
        self.put_body(put, body).await
    }

    pub(super) async fn put_body(&self, put: &pb::PresignedPut, body: Bytes) -> Result<(), String> {
        send_retrying(&format!("put {}", put.chunk_id), || {
            self.http.put(&put.url).body(body.clone())
        })
        .await?;
        Ok(())
    }
}

enum Failure {
    Transient(String),
    Final(String),
}

pub(super) fn store_client(connect: Duration, read: Duration) -> Result<reqwest::Client, String> {
    reqwest::Client::builder()
        .connect_timeout(connect)
        .read_timeout(read)
        .build()
        .map_err(|e| format!("build store client: {e}"))
}

pub(super) async fn get_retrying(http: &reqwest::Client, url: &str) -> Result<Bytes, String> {
    retrying(|| async {
        send_once("get", http.get(url))
            .await?
            .bytes()
            .await
            .map_err(|e| Failure::Transient(format!("get body: {}", causes(e))))
    })
    .await
}

async fn send_retrying(
    label: &str,
    build: impl Fn() -> reqwest::RequestBuilder,
) -> Result<reqwest::Response, String> {
    retrying(|| send_once(label, build())).await
}

async fn retrying<T, F>(attempt: impl Fn() -> F) -> Result<T, String>
where
    F: Future<Output = Result<T, Failure>>,
{
    let mut tries = 0;
    loop {
        let failure = match attempt().await {
            Ok(v) => return Ok(v),
            Err(Failure::Final(e)) => return Err(e),
            Err(Failure::Transient(e)) => e,
        };
        tries += 1;
        if tries >= ATTEMPTS {
            return Err(failure);
        }
        tokio::time::sleep(RETRY_BASE * 2u32.pow(tries - 1)).await;
    }
}

async fn send_once(
    label: &str,
    req: reqwest::RequestBuilder,
) -> Result<reqwest::Response, Failure> {
    match req.send().await {
        Ok(r) if r.status().is_success() => Ok(r),
        Ok(r) if !retryable(r.status()) => Err(Failure::Final(format!("{label}: {}", r.status()))),
        Ok(r) => Err(Failure::Transient(format!("{label}: {}", r.status()))),
        Err(e) => Err(Failure::Transient(format!("{label}: {}", causes(e)))),
    }
}

fn retryable(status: reqwest::StatusCode) -> bool {
    status.is_server_error()
        || status == reqwest::StatusCode::REQUEST_TIMEOUT
        || status == reqwest::StatusCode::TOO_MANY_REQUESTS
}

fn causes(e: reqwest::Error) -> String {
    let e = e.without_url();
    let mut out = e.to_string();
    let mut next = std::error::Error::source(&e);
    while let Some(c) = next {
        out.push_str(": ");
        out.push_str(&c.to_string());
        next = c.source();
    }
    out
}

#[cfg(test)]
mod tests {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::sync::mpsc;

    use super::*;

    #[tokio::test]
    async fn a_store_that_never_answers_fails_the_transfer() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}/chunk", listener.local_addr().unwrap());
        let (held, mut accepted) = mpsc::channel(ATTEMPTS as usize);
        tokio::spawn(async move {
            while let Ok((conn, _)) = listener.accept().await {
                held.send(conn).await.unwrap();
            }
        });
        let http = store_client(Duration::from_secs(1), Duration::from_millis(200)).unwrap();
        let result = tokio::time::timeout(
            Duration::from_secs(10),
            send_retrying("get", || http.get(&url)),
        )
        .await
        .expect("a silent store stalls the transfer");
        assert!(result.is_err());
        for _ in 0..ATTEMPTS {
            assert!(accepted.recv().await.is_some());
        }
    }

    #[tokio::test]
    async fn a_store_that_refuses_the_connection_is_reported_without_the_presigned_url() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!(
            "http://{}/chunk?X-Amz-Signature=secret",
            listener.local_addr().unwrap()
        );
        drop(listener);
        let http = store_client(Duration::from_secs(1), Duration::from_secs(1)).unwrap();
        let err = get_retrying(&http, &url).await.unwrap_err();
        assert!(err.starts_with("get: "), "{err}");
        assert!(!err.contains("X-Amz-Signature"), "{err}");
    }

    #[tokio::test]
    async fn a_body_cut_short_is_fetched_again() {
        let url = cutting_store(1).await;
        let http = store_client(Duration::from_secs(1), Duration::from_secs(1)).unwrap();
        let got = get_retrying(&http, &url).await.unwrap();
        assert_eq!(&got[..], b"sealed");
    }

    #[tokio::test]
    async fn a_body_cut_short_every_time_reports_why() {
        let url = cutting_store(ATTEMPTS).await;
        let http = store_client(Duration::from_secs(1), Duration::from_secs(1)).unwrap();
        let err = get_retrying(&http, &url).await.unwrap_err();
        assert!(
            err.starts_with("get body: error decoding response body: "),
            "{err}"
        );
    }

    async fn cutting_store(cuts: u32) -> String {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}/chunk", listener.local_addr().unwrap());
        tokio::spawn(async move {
            let mut served = 0;
            while let Ok((mut conn, _)) = listener.accept().await {
                let mut req = [0u8; 1024];
                let _ = conn.read(&mut req).await;
                let body: &[u8] = if served < cuts { b"sea" } else { b"sealed" };
                let head = "HTTP/1.1 200 OK\r\ncontent-length: 6\r\nconnection: close\r\n\r\n";
                conn.write_all(head.as_bytes()).await.unwrap();
                conn.write_all(body).await.unwrap();
                served += 1;
            }
        });
        url
    }
}
