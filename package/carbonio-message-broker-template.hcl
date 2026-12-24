// Generated from the packaged template by carbonio-message-broker setup and, in the sidecar image,
// at container start: local edits to this file are overwritten.
// To change the values, set them in /etc/zextras/service-discover/carbonio-message-broker.env
// (KEY=value lines; in the sidecar image, container environment variables).
// Invalid values fall back to the defaults printed at the end of carbonio-message-broker setup.

{{ $duration := "^([0-9]+(ns|us|ms|s|m|h))+$" -}}
{{ $check_timeout := "1s" }}{{ if env "CHECK_TIMEOUT" | regexMatch $duration }}{{ $check_timeout = env "CHECK_TIMEOUT" }}{{ end -}}
{{ $check_interval := "5s" }}{{ if env "CHECK_INTERVAL" | regexMatch $duration }}{{ $check_interval = env "CHECK_INTERVAL" }}{{ end -}}
services {
  check {
    tcp      = "127.78.0.18:10000"
    timeout  = "{{ $check_timeout }}"
    interval = "{{ $check_interval }}"
  }
  connect {
    sidecar_service {
      proxy {
        local_service_address = "127.78.0.18"
        expose {
          paths = [
            {
              path            = "/metrics"
              local_path_port = 15692
              listener_port   = 21516
            },
            {
              path            = "/metrics/detailed"
              local_path_port = 15692
              listener_port   = 21517
            }
          ]
        }
      }
    }
  }

  name = "carbonio-message-broker"
  port = 10000
  tags = ["prometheus-exporter"]
  meta = {
    prom_port          = "21516"
    prom_port_detailed = "21517"
  }
}
