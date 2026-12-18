test_metrics() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc config set core.https_address "${LXD_ADDR}"

  lxc launch testimage c1
  lxc init --empty c2

  # create another container in the non default project
  lxc project create foo -c features.images=false -c features.profiles=false
  lxc launch testimage c3 --project foo

  # create but dont start a container in separate non default project to check for stopped instance accounting.
  lxc project create foo2 -c features.images=false -c features.profiles=false
  lxc init --empty c4 --project foo2

  if [ "${LXD_VM_TESTS}" = "1" ]; then
    lxc launch --vm --empty v1 -c limits.memory=128MiB -d "${SMALL_ROOT_DISK}"
    lxc init   --vm --empty v2 -c limits.memory=128MiB -d "${SMALL_ROOT_DISK}"

    lxc launch --vm --empty v3 -c limits.memory=128MiB -d "${SMALL_ROOT_DISK}" --project foo
    lxc init   --vm --empty v4 -c limits.memory=128MiB -d "${SMALL_ROOT_DISK}" --project foo2
  fi

  echo "==> c1 metrics should show as the container is running"
  lxc query "/1.0/metrics" | grep -F 'name="c1"'
  lxc query "/1.0/metrics?project=default" | grep -F 'name="c1"'

  echo "==> c2 metrics should not be shown as the container is stopped"
  ! lxc query "/1.0/metrics" | grep -F 'name="c2"' || false
  ! lxc query "/1.0/metrics?project=default" | grep -F 'name="c2"' || false

  echo "==> Check that we can get the count of existing instances"
  lxc query /1.0/metrics | grep -xF 'lxd_instances{project="default",type="container"} 2'
  lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo",type="container"} 1'
  lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo2",type="container"} 1'

  if [ "${LXD_VM_TESTS}" = "1" ]; then
    echo "==> Ensure lxd_instances reports VM count properly (0)"
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="default",type="virtual-machine"} 2'
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo",type="virtual-machine"} 1'
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo2",type="virtual-machine"} 1'

    echo "==> Ensure lxd_cpu_effective_total reports the VM's CPU count"
    lxc query /1.0/metrics | grep -xF 'lxd_cpu_effective_total{name="v1",project="default",state="RUNNING",type="virtual-machine"} 1'
  else
    echo "==> Ensure lxd_instances reports VM count properly (0)"
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="default",type="virtual-machine"} 0'
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo",type="virtual-machine"} 0'
    lxc query /1.0/metrics | grep -xF 'lxd_instances{project="foo2",type="virtual-machine"} 0'
  fi

  echo "==> c3 metrics from another project also show up for non metrics unrestricted certificate"
  lxc query "/1.0/metrics" | grep -F 'name="c3"'
  lxc query "/1.0/metrics?project=foo" | grep -F 'name="c3"'

  echo "==> create new certificate"
  gen_cert_and_key "metrics"

  echo "==> this should fail as the certificate is not trusted yet"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F '"error_code":403'

  echo "==> trust newly created certificate for metrics only"
  lxc config trust add "${LXD_CONF}/metrics.crt" --type=metrics
  lxc config trust show "$(cert_fingerprint "${LXD_CONF}/metrics.crt")" | grep -xF "restricted: false"

  echo "==> c1 metrics should show as the container is running"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F 'name="c1"'
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=default" | grep -F 'name="c1"'

  echo "==> c2 metrics should not be shown as the container is stopped"
  ! CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F 'name="c2"' || false
  ! CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=default" | grep -F 'name="c2"' || false

  echo "==> c3 metrics from another project should be shown for unrestricted certificate"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F 'name="c3"'
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=foo" | grep -F 'name="c3"'

  echo "==> internal server metrics should be shown as the certificate is not restricted"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -E "^lxd_warnings_total [0-9]+$"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=default" | grep -E "^lxd_warnings_total [0-9]+$"

  echo "==> make sure nothing else can be done with this certificate"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/instances" | grep -F '"error_code":403'

  metrics_addr="127.0.0.1:$(local_tcp_port)"

  lxc config set core.metrics_address "${metrics_addr}"

  echo "==> c1 metrics should be shown as the container is running"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics" | grep -F 'name="c1"'
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep -F 'name="c1"'

  echo "==> c2 metrics should not be shown as the container is stopped"
  ! CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics" | grep -F 'name="c2"' || false
  ! CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep -F 'name="c2"' || false

  echo "==> c3 metrics from another project should  be shown for unrestricted metrics certificate"
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F 'name="c3"'
  CERTNAME=metrics my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=foo" | grep -F 'name="c3"'

  echo "==> internal server metrics should be shown as the certificate is not restricted"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics" | grep -E "^lxd_warnings_total [0-9]+$"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep -E "^lxd_warnings_total [0-9]+$"

  echo "==> make sure no other endpoint is available"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/instances" | grep -F '"error_code":404'

  echo "==> create new (restricted) certificate"
  gen_cert_and_key "metrics-restricted"

  echo "==> trust newly created certificate for metrics only and mark it as restricted for the foo project"
  lxc config trust add "${LXD_CONF}/metrics-restricted.crt" --type=metrics --restricted --projects foo
  lxc config trust show "$(cert_fingerprint "${LXD_CONF}/metrics-restricted.crt")" | grep -xF "restricted: true"

  echo "==> c3 metrics should be showned"
  CERTNAME=metrics-restricted my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=foo" | grep -F 'name="c3"'

  echo "==> c3 metrics are shown even without specifying the project"
  # If no project is specified, all metrics accessible by the restricted certificate are returned.
  # This way, a certificate covering multiple projects can be used to scrape all the metrics in one scoop.
  CERTNAME=metrics-restricted my_curl -X GET "https://${LXD_ADDR}/1.0/metrics" | grep -F 'name="c3"'

  echo "==> other projects metrics aren't visible as they aren't allowed for the restricted certificate"
  [ "$(CERTNAME=metrics-restricted my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=default" -w "%{http_code}" -o /dev/null)" = "403" ]
  [ "$(CERTNAME=metrics-restricted my_curl -X GET "https://${LXD_ADDR}/1.0/metrics?project=foo2" -w "%{http_code}" -o /dev/null)" = "403" ]

  echo "==> c1 and c2 metrics are not visible as they are in another project"
  ! CERTNAME=metrics-restricted my_curl -X GET "https://${metrics_addr}/1.0/metrics?project=foo" | grep -F 'name="c1"' || false
  ! CERTNAME=metrics-restricted my_curl -X GET "https://${metrics_addr}/1.0/metrics?project=foo" | grep -F 'name="c2"' || false

  echo "==> Check that we can get the count of existing containers. There should be two in the default project: c1 (RUNNING) and c2 (STOPPED)"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics" | grep -xF 'lxd_instances{project="default",type="container"} 2'
  sleep 9
  echo "==> Try again after the metric cache has expired (TTL=8s). We should still see two containers"
  CERTNAME=metrics my_curl -X GET "https://${metrics_addr}/1.0/metrics" | grep -xF 'lxd_instances{project="default",type="container"} 2'

  echo "==> test unauthenticated connections"
  ! curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep -F 'name="c1"' || false
  ! curl -k -s -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep -F 'name="c1"' || false
  lxc config set core.metrics_authentication=false
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep -F 'name="c1"'
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep -F 'name="c1"'

  echo "==> Filesystem metrics should contain instance type"
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep "^lxd_filesystem_avail_bytes" | grep -F 'type="container"'
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics?project=default" | grep "^lxd_filesystem_avail_bytes" | grep -F 'type="container"'

  echo "==> API requests metrics should be included"
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep "^lxd_api_requests_completed_total" | grep -F 'entity_type="server"'
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep "^lxd_api_requests_completed_total" | grep -F 'result="succeeded"'
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep "^lxd_api_requests_ongoing" | grep -F 'entity_type="server"'

  echo "==> Test lxd_api_requests_completed_total increment with different results"
  previous="$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="instance",result="succeeded"}/ {print $2}')"
  lxc list -c n # Uses /1.0/instances
  [ "$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="instance",result="succeeded"}/ {print $2}')" -eq $((previous+1)) ]

  previous="$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="server",result="error_client"}/ {print $2}')"
  ! lxc query "/not/an/endpoint" || false # returns a 404 status code and is considered a client error.
  [ "$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="server",result="error_client"}/ {print $2}')" -eq $((previous+1)) ]

  previous="$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="instance",result="error_server"}/ {print $2}')"
  lxc storage create broken dir
  rmdir "$(lxc storage get broken source)"/containers # Break the storage pool.
  ! lxc init testimage failed-container -s broken || false  # Error when creating a container on broken.
  [ "$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_completed_total{entity_type="instance",result="error_server"}/ {print $2}')" -eq $((previous+1)) ]

  echo "==> Test lxd_api_requests_ongoing increment and decrement"
  previous="$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_ongoing{entity_type="instance"}/ {print $2}')"
  lxc exec c1 -- sleep 3 &
  sleep 0.5
  [ "$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_ongoing{entity_type="instance"}/ {print $2}')" -eq $((previous+1)) ]
  wait $!
  [ "$(curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | awk '/^lxd_api_requests_ongoing{entity_type="instance"}/ {print $2}')" -eq "$previous" ]

  if [ "${LXD_VM_TESTS}" = "1" ]; then
    lxc delete -f v1
    lxc delete v2
    lxc delete -f v3 --project foo
    lxc delete v4 --project foo2
  fi

  echo "==> Guest controlled interface names cannot forge metrics"
  c1_pid="$(lxc query /1.0/instances/c1/state | jq --exit-status '.pid')"
  nsenter -n -t "${c1_pid}" -- ip link add 'a",forged="1' type dummy # An unescaped quote would close the label and forge another.
  nsenter -n -t "${c1_pid}" -- ip link add "$(printf 'bad\xffname')" type dummy # Invalid names must be dropped before JSON encoding.
  nsenter -n -t "${c1_pid}" -- ip link add "$(printf 'bad\xfename')" type dummy # Replacing the bad byte would collide with the name above.
  lxd forknet info -- "${c1_pid}" -1 | jq --exit-status 'with_entries(select(.key | startswith("bad"))) | length == 0' # Check before adding the valid name so JSON key collisions cannot hide a failure.
  nsenter -n -t "${c1_pid}" -- ip link add "$(printf 'bad\357\277\275name')" type dummy # A valid U+FFFD name must survive unchanged.
  lxd forknet info -- "${c1_pid}" -1 | jq --exit-status --arg name "$(printf 'bad\357\277\275name')" 'with_entries(select(.key | startswith("bad"))) | keys == [$name]' # Exercise the JSON-backed fallback explicitly.
  sleep 9 # Wait for the metric cache to expire (TTL=8s) so the new interfaces show up.
  injection_metrics="$(lxc query /1.0/metrics)"
  echo "${injection_metrics}" | grep -F 'device="a\",forged=\"1"'
  ! echo "${injection_metrics}" | grep -F 'forged="1"' || false
  [ "$(echo "${injection_metrics}" | grep '^lxd_network_receive_bytes_total{' | grep -F 'name="c1"' | grep -cF 'device="bad')" -eq 1 ]
  echo "${injection_metrics}" | grep '^lxd_network_receive_bytes_total{' | grep -F "$(printf 'device="bad\357\277\275name"')" # Only the valid name remains.
  echo "${injection_metrics}" | grep -F 'device="eth0"' # The rest of the scrape is unaffected.

  echo "==> Test an unusable metrics address is reported and does not disturb the daemon"
  # A TEST-NET-1 address is never assigned locally, so binding it fails. Keep
  # stderr so the failure can be checked to be the bind rather than the address
  # being rejected for another reason.
  if out="$(lxc config set core.metrics_address "192.0.2.1:9443" 2>&1)"; then
    echo "ERROR: Setting an unusable metrics address unexpectedly succeeded"
    exit 1
  fi

  echo "${out}" | grep -F "Cannot listen on http socket"

  # The daemon must be unaffected: the configured listener still serves and the
  # API still answers.
  curl -k -s -X GET "https://${metrics_addr}/1.0/metrics" | grep -F 'name="c1"'
  lxc query /1.0 >/dev/null

  lxc config set core.metrics_address="" core.metrics_authentication=""
  lxc config trust remove "$(cert_fingerprint "${LXD_CONF}/metrics.crt")"
  lxc config trust remove "$(cert_fingerprint "${LXD_CONF}/metrics-restricted.crt")"
  lxc storage delete broken
  lxc delete -f c1 c2
  lxc delete -f c3 --project foo
  lxc delete -f c4 --project foo2
  lxc project rm foo
  lxc project rm foo2
}
