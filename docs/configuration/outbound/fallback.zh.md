# Fallback

本 fork 扩展。新连接按配置顺序选择第一个健康且支持相应网络的出站。延迟不参与排序。切换时保留已有连接，全部不可用时拒绝新连接并继续探测。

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

请替换示例地址，并定义 1 至 32 个支持 TCP 的候选出站。探测通过每个候选发送 HTTPS GET，仅接受 2xx，不跟随重定向。回环 IP 可用 HTTP。UDP 复用 TCP 探测结果，并跳过不支持 UDP 的候选。

启动时立即并发探测，整轮结束后统一选择。首轮成功即可使用。之后连续失败达到失败阈值才移出，连续成功达到恢复阈值才重新参与选择。高优先级节点恢复后自动回切。

示例中最后四项为默认值。间隔至少 1 秒，超时大于 0 且不超过 30 秒，两个阈值均为正整数。
