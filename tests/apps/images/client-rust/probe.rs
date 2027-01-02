//! Keeps a reflector of ConfigMaps and holds a lease, if it gets it. See common/probe-smoke.sh for what it answers.
//! kube-rs has no leader election, so this has the usual one: renewed every 2 s, given up after 10, taken over after 15.

use std::{
    pin::pin,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::{Duration, Instant},
};

use futures::StreamExt;
use k8s_openapi::api::{coordination::v1::Lease, core::v1::ConfigMap};
use kube::{
    Client, ResourceExt,
    api::{Api, PostParams},
    runtime::{WatchStreamExt, reflector, watcher},
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};

fn object<T: serde::de::DeserializeOwned>(v: serde_json::Value) -> T {
    serde_json::from_value(v).unwrap()
}

/// Takes or renews the lease. `seen` is its version, and when that was new.
async fn renew(leases: &Api<Lease>, me: &str, seen: &mut (String, Instant)) -> kube::Result<bool> {
    let Some(mut lease) = leases.get_opt("probe").await? else {
        let spec = serde_json::json!({"metadata": {"name": "probe"}, "spec": {"holderIdentity": me, "leaseDurationSeconds": 15}});
        leases.create(&PostParams::default(), &object(spec)).await?;
        return Ok(true);
    };
    let version = lease.resource_version().unwrap_or_default();
    if seen.0 != version {
        *seen = (version, Instant::now());
    }
    let spec = lease.spec.get_or_insert_default();
    if spec.holder_identity.as_deref() != Some(me) && seen.1.elapsed() < Duration::from_secs(15) {
        return Ok(false);
    }
    spec.holder_identity = Some(me.to_string());
    spec.lease_transitions = Some(spec.lease_transitions.unwrap_or(0) + 1); // so that each renewal is a change
    leases.replace("probe", &PostParams::default(), &lease).await?;
    Ok(true)
}

async fn elect(leases: Api<Lease>, me: String, leading: Arc<AtomicBool>) {
    let (mut renewed, mut seen) = (Instant::now(), (String::new(), Instant::now()));
    loop {
        match tokio::time::timeout(Duration::from_secs(5), renew(&leases, &me, &mut seen)).await {
            Ok(Ok(true)) => {
                renewed = Instant::now();
                leading.store(true, Ordering::SeqCst);
            }
            Ok(Ok(false)) => leading.store(false, Ordering::SeqCst),
            other => {
                eprintln!("lease: {other:?}");
                if renewed.elapsed() > Duration::from_secs(10) {
                    leading.store(false, Ordering::SeqCst);
                }
            }
        }
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let client = Client::try_default().await?;
    let maps: Api<ConfigMap> = Api::default_namespaced(client.clone());
    let (reader, writer) = reflector::store::<ConfigMap>();
    let watched = maps.clone();
    tokio::spawn(async move {
        let stream = watcher(watched, watcher::Config::default().labels("probe=yes"))
            .default_backoff()
            .reflect(writer)
            .applied_objects();
        let mut stream = pin!(stream);
        while let Some(event) = stream.next().await {
            if let Err(err) = event {
                eprintln!("watch: {err}");
            }
        }
    });
    let leading = Arc::new(AtomicBool::new(false));
    tokio::spawn(elect(Api::default_namespaced(client), std::env::var("POD")?, leading.clone()));

    let listener = tokio::net::TcpListener::bind("0.0.0.0:8080").await?;
    loop {
        let (mut conn, _) = listener.accept().await?;
        let (reader, maps, leading) = (reader.clone(), maps.clone(), leading.clone());
        tokio::spawn(async move {
            // curl and the kubelet send a short request at once, or its body right after.
            let mut request = Vec::new();
            let mut part = [0; 4096];
            let (head, body) = loop {
                match conn.read(&mut part).await {
                    Ok(n) if n > 0 => request.extend_from_slice(&part[..n]),
                    _ => return,
                }
                let text = String::from_utf8_lossy(&request).to_string();
                let Some((head, body)) = text.split_once("\r\n\r\n") else { continue };
                let length = head.lines().find_map(|l| l.to_lowercase().strip_prefix("content-length:")?.trim().parse().ok());
                if body.len() >= length.unwrap_or(0) {
                    break (head.to_string(), body.to_string());
                }
            };
            let (code, text) = match head.split(' ').nth(1).unwrap_or_default() {
                "/ping" if tokio::time::timeout(Duration::from_secs(1), reader.wait_until_ready()).await.is_ok() => (200, String::new()),
                "/ping" => (503, String::new()),
                "/store" => (200, reader.state().iter().map(|m| format!("{}={}\n", m.name_any(), m.data.as_ref().map_or("", |d| &d["value"]))).collect()),
                "/leader" => (200, if leading.load(Ordering::SeqCst) { "yes" } else { "no" }.to_string()),
                "/write" => {
                    let map = object(serde_json::json!({"metadata": {"name": "value", "labels": {"probe": "yes"}}, "data": {"value": body}}));
                    match maps.create(&PostParams::default(), &map).await {
                        Ok(_) => (200, String::new()),
                        Err(err) => (500, err.to_string()),
                    }
                }
                _ => (404, String::new()),
            };
            let answer = format!("HTTP/1.1 {code} -\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{text}", text.len());
            let _ = conn.write_all(answer.as_bytes()).await;
        });
    }
}
