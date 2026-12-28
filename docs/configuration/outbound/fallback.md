# Fallback

This fork selects the first healthy outbound in configuration order that supports the requested network. Latency does not affect priority. Existing connections stay open. If all candidates fail, new connections fail and probes continue.

```json
{
  "type": "fallback",
  "tag": "Proxy",
  "outbounds": ["HK", "TW", "US"],
  "url": "https://health.example.com/ready",
  "interval": "60s",
  "timeout": "5s",
  "failure_threshold": 3,
  "recovery_threshold": 2
}
```

Replace the example URL and define 1–32 TCP-capable outbounds. Each probe sends an HTTPS GET through its candidate. Only 2xx responses succeed. Redirects are disabled. HTTP is allowed for loopback IPs. UDP uses the same health result and skips TCP-only candidates.

Probes run concurrently at startup. Selection takes effect after the entire round completes. Initial successes qualify immediately. Subsequent consecutive failures and successes count toward the failure and recovery thresholds. Higher-priority candidates regain precedence on recovery.

The last four fields show their defaults. The minimum interval is 1 second. Timeout must be positive and at most 30 seconds. Both thresholds must be positive integers.
