package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

const (
	helperPodLabel    = "app=tls-scanner-helper"
	nsenterRetries    = 5
	nsenterRetrySleep = 3 * time.Second
)

// initHelperPods discovers helper DaemonSet pods and populates the helperPods map.
// Returns an error only if no helper pods are found at all.
func (k *K8sClient) initHelperPods() error {
	helpers, err := k.discoverHelperPods()
	if err != nil {
		return fmt.Errorf("failed to discover helper pods: %v", err)
	}
	if len(helpers) == 0 {
		return fmt.Errorf("no helper DaemonSet pods found with label %s", helperPodLabel)
	}
	k.helperPods = helpers
	log.Printf("Discovered %d helper pods across cluster nodes", len(helpers))
	for node, pod := range helpers {
		log.Printf("  Node %s -> helper pod %s/%s", node, pod.Namespace, pod.Name)
	}
	return nil
}

// discoverHelperPods lists pods with the helper DaemonSet label and builds
// a map from node name to HelperPodInfo.
func (k *K8sClient) discoverHelperPods() (map[string]HelperPodInfo, error) {
	pods, err := k.clientset.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{
		LabelSelector: helperPodLabel,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list helper pods: %v", err)
	}

	helpers := make(map[string]HelperPodInfo)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != v1.PodRunning {
			log.Printf("Skipping helper pod %s/%s on node %s: phase=%s", pod.Namespace, pod.Name, pod.Spec.NodeName, pod.Status.Phase)
			continue
		}
		if len(pod.Spec.Containers) == 0 {
			continue
		}
		helpers[pod.Spec.NodeName] = HelperPodInfo{
			Name:      pod.Name,
			Namespace: pod.Namespace,
			Container: pod.Spec.Containers[0].Name,
			NodeName:  pod.Spec.NodeName,
		}
	}
	return helpers, nil
}

// getContainerRuntimeAndID extracts the container runtime name and container ID
// from a pod's first container status. The ContainerID field has the format
// "runtime://containerID" (e.g. "cri-o://abc123...").
func getContainerRuntimeAndID(pod *v1.Pod) (runtime, containerID string, err error) {
	if len(pod.Status.ContainerStatuses) == 0 {
		return "", "", fmt.Errorf("pod %s/%s has no container statuses", pod.Namespace, pod.Name)
	}

	rawID := pod.Status.ContainerStatuses[0].ContainerID
	if rawID == "" {
		return "", "", fmt.Errorf("pod %s/%s first container has empty ContainerID", pod.Namespace, pod.Name)
	}

	parts := strings.SplitN(rawID, "://", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected ContainerID format %q in pod %s/%s", rawID, pod.Namespace, pod.Name)
	}
	return parts[0], parts[1], nil
}

// getContainerPID retrieves the host PID of a container by exec'ing crictl inspect
// into the helper pod on the same node.
func (k *K8sClient) getContainerPID(containerID, runtime string, helper HelperPodInfo) (int, error) {
	var pidCmd string
	switch runtime {
	case "cri-o", "containerd":
		pidCmd = fmt.Sprintf("chroot /host crictl inspect --output go-template --template '{{.info.pid}}' %s 2>/dev/null", containerID)
	case "docker", "docker-pullable":
		pidCmd = fmt.Sprintf("chroot /host docker inspect -f '{{.State.Pid}}' %s 2>/dev/null", containerID)
	default:
		return 0, fmt.Errorf("unsupported container runtime %q", runtime)
	}

	stdout, stderr, err := k.execInHelper(helper, pidCmd)
	if err != nil {
		return 0, fmt.Errorf("crictl inspect failed on node %s: %v (stderr: %s)", helper.NodeName, err, stderr)
	}

	pidStr := strings.TrimSpace(stdout)
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse PID %q from crictl inspect: %v", pidStr, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("got invalid PID %d for container %s", pid, containerID)
	}
	return pid, nil
}

// execNSEnter runs a command inside a container's network namespace using nsenter,
// executed from the helper pod on the same node.
// Only enters the network namespace (-n), matching the certsuite pattern.
// The command runs with the helper pod's filesystem, so all tools installed
// in the scanner image (lsof, ss, etc.) are available.
func (k *K8sClient) execNSEnter(helper HelperPodInfo, pid int, command string) (stdout, stderr string, err error) {
	// Match certsuite: only -n (network namespace), no -p, no --
	// This ensures the command runs with the helper pod's mount namespace
	// (filesystem), so tools from the scanner image are available.
	nsenterCmd := fmt.Sprintf("nsenter -t %d -n %s", pid, command)

	for attempt := 1; attempt <= nsenterRetries; attempt++ {
		stdout, stderr, err = k.execInHelper(helper, nsenterCmd)
		if err == nil {
			return stdout, stderr, nil
		}
		if attempt < nsenterRetries {
			log.Printf("nsenter attempt %d/%d failed on node %s: %v, retrying in %v...", attempt, nsenterRetries, helper.NodeName, err, nsenterRetrySleep)
			time.Sleep(nsenterRetrySleep)
		}
	}
	return "", "", fmt.Errorf("nsenter failed after %d attempts on node %s: %v", nsenterRetries, helper.NodeName, err)
}

// execInHelper executes a shell command inside a helper pod via the K8s exec API.
func (k *K8sClient) execInHelper(helper HelperPodInfo, command string) (string, string, error) {
	req := k.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(helper.Name).
		Namespace(helper.Namespace).
		SubResource("exec")

	req.VersionedParams(&v1.PodExecOptions{
		Container: helper.Container,
		Command:   []string{"sh", "-c", command},
		Stdin:     false,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(k.restCfg, "POST", req.URL())
	if err != nil {
		return "", "", fmt.Errorf("failed to create executor for helper pod %s/%s: %v", helper.Namespace, helper.Name, err)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	err = exec.StreamWithContext(context.Background(), remotecommand.StreamOptions{
		Stdout: &stdoutBuf,
		Stderr: &stderrBuf,
	})

	return stdoutBuf.String(), stderrBuf.String(), err
}

// getProcessMapNSEnter uses nsenter to run ss/lsof inside the target container's
// network namespace via the helper pod. Only the network namespace is entered,
// so all tools from the helper pod's filesystem (scanner image) are available.
func (k *K8sClient) getProcessMapNSEnter(pod PodInfo) (map[string]map[int]string, map[string]map[int]ListenInfo, error) {
	processMap := make(map[string]map[int]string)
	listenInfoMap := make(map[string]map[int]ListenInfo)

	if pod.Pod == nil || pod.NodeName == "" {
		return processMap, listenInfoMap, fmt.Errorf("pod %s/%s missing node name or pod object", pod.Namespace, pod.Name)
	}

	helper, ok := k.helperPods[pod.NodeName]
	if !ok {
		return processMap, listenInfoMap, fmt.Errorf("no helper pod found on node %s for pod %s/%s", pod.NodeName, pod.Namespace, pod.Name)
	}

	runtime, containerID, err := getContainerRuntimeAndID(pod.Pod)
	if err != nil {
		return processMap, listenInfoMap, fmt.Errorf("could not get container runtime/ID for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	log.Printf("Pod %s/%s: runtime=%s, containerID=%s, node=%s", pod.Namespace, pod.Name, runtime, containerID[:min(12, len(containerID))], pod.NodeName)

	pid, err := k.getContainerPID(containerID, runtime, helper)
	if err != nil {
		return processMap, listenInfoMap, fmt.Errorf("could not get PID for container %s in pod %s/%s: %v", containerID[:min(12, len(containerID))], pod.Namespace, pod.Name, err)
	}
	log.Printf("Pod %s/%s: container PID=%d", pod.Namespace, pod.Name, pid)

	// Try ss first (most reliable -- only needs network namespace, uses helper pod's tools)
	stdout, stderr, err := k.execNSEnter(helper, pid, "ss -tlnH")
	if err != nil {
		log.Printf("ss via nsenter failed for pod %s/%s (stderr: %s): %v", pod.Namespace, pod.Name, stderr, err)
		// Try reading /proc/net/tcp from the host filesystem as last resort
		return k.getProcessMapFromProc(pod, helper, pid)
	}

	if strings.TrimSpace(stdout) == "" {
		log.Printf("nsenter ss returned empty output for pod %s/%s (no listening processes)", pod.Namespace, pod.Name)
		return processMap, listenInfoMap, nil
	}

	return parseSSOutput(stdout, pod)
}

// getProcessMapFromProc reads /host/proc/<pid>/net/tcp directly from the host
// filesystem through the helper pod. This is the most reliable fallback since
// it doesn't require any tools inside namespaces.
func (k *K8sClient) getProcessMapFromProc(pod PodInfo, helper HelperPodInfo, pid int) (map[string]map[int]string, map[string]map[int]ListenInfo, error) {
	processMap := make(map[string]map[int]string)
	listenInfoMap := make(map[string]map[int]ListenInfo)

	// Read /proc/<pid>/net/tcp from the host filesystem (mounted at /host)
	// This shows TCP sockets in the container's network namespace
	cmd := fmt.Sprintf("cat /host/proc/%d/net/tcp /host/proc/%d/net/tcp6 2>/dev/null", pid, pid)
	stdout, stderr, err := k.execInHelper(helper, cmd)
	if err != nil {
		return processMap, listenInfoMap, fmt.Errorf("failed to read /proc/net/tcp for pid %d: %v (stderr: %s)", pid, err, stderr)
	}

	if strings.TrimSpace(stdout) == "" {
		return processMap, listenInfoMap, nil
	}

	return parseProcNetTCP(stdout, pod)
}

// parseProcNetTCP parses /proc/net/tcp output to extract listening ports.
// Format: sl local_address rem_address st tx_queue:rx_queue ...
// local_address is hex IP:port, st=0A means LISTEN
func parseProcNetTCP(output string, pod PodInfo) (map[string]map[int]string, map[string]map[int]ListenInfo, error) {
	processMap := make(map[string]map[int]string)
	listenInfoMap := make(map[string]map[int]ListenInfo)

	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "sl") {
			continue // skip header
		}

		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}

		// State 0A = LISTEN
		if fields[3] != "0A" {
			continue
		}

		// Parse local_address (hex format: ADDR:PORT)
		addrParts := strings.Split(fields[1], ":")
		if len(addrParts) != 2 {
			continue
		}

		port64, err := strconv.ParseInt(addrParts[1], 16, 32)
		if err != nil {
			continue
		}
		port := int(port64)

		// Determine listen address from hex
		listenAddr := parseHexAddr(addrParts[0])

		for _, ip := range pod.IPs {
			if _, ok := processMap[ip]; !ok {
				processMap[ip] = make(map[int]string)
			}
			if _, ok := listenInfoMap[ip]; !ok {
				listenInfoMap[ip] = make(map[int]ListenInfo)
			}
			processMap[ip][port] = ""
			listenInfoMap[ip][port] = ListenInfo{
				Port:          port,
				ListenAddress: listenAddr,
				ProcessName:   "",
			}
			log.Printf("proc/net/tcp: pod %s/%s IP %s port %d (listen: %s)", pod.Namespace, pod.Name, ip, port, listenAddr)
		}
	}

	return processMap, listenInfoMap, nil
}

// parseHexAddr converts a hex-encoded IP address from /proc/net/tcp to a string.
func parseHexAddr(hex string) string {
	if hex == "00000000" || hex == "00000000000000000000000000000000" {
		return "*"
	}
	if len(hex) == 8 {
		// IPv4: stored as little-endian 32-bit
		b0, _ := strconv.ParseUint(hex[6:8], 16, 8)
		b1, _ := strconv.ParseUint(hex[4:6], 16, 8)
		b2, _ := strconv.ParseUint(hex[2:4], 16, 8)
		b3, _ := strconv.ParseUint(hex[0:2], 16, 8)
		return fmt.Sprintf("%d.%d.%d.%d", b0, b1, b2, b3)
	}
	// IPv6 or unknown
	return "*"
}

// parseSSOutput parses ss -tlnH output into process and listen info maps.
// ss -tlnH output format: LISTEN  0  128  *:8443  *:*
// (no process info since we only enter network namespace, not PID namespace)
func parseSSOutput(output string, pod PodInfo) (map[string]map[int]string, map[string]map[int]ListenInfo, error) {
	processMap := make(map[string]map[int]string)
	listenInfoMap := make(map[string]map[int]ListenInfo)

	lines := strings.Split(output, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		// ss -tlnH output: State Recv-Q Send-Q Local-Address:Port Peer-Address:Port [Process]
		if len(fields) < 4 {
			continue
		}

		localAddr := fields[3]
		lastColon := strings.LastIndex(localAddr, ":")
		if lastColon == -1 {
			continue
		}

		listenAddr := localAddr[:lastColon]
		portStr := localAddr[lastColon+1:]
		port, err := strconv.Atoi(portStr)
		if err != nil {
			continue
		}

		if listenAddr == "*" || listenAddr == "0.0.0.0" || listenAddr == "[::]" {
			listenAddr = "*"
		}

		// Extract process name if available (only present with -p flag and PID namespace access)
		processName := ""
		for _, field := range fields {
			if strings.HasPrefix(field, "users:") {
				start := strings.Index(field, "((\"")
				if start != -1 {
					end := strings.Index(field[start+3:], "\"")
					if end != -1 {
						processName = field[start+3 : start+3+end]
					}
				}
				break
			}
		}

		for _, ip := range pod.IPs {
			if _, ok := processMap[ip]; !ok {
				processMap[ip] = make(map[int]string)
			}
			if _, ok := listenInfoMap[ip]; !ok {
				listenInfoMap[ip] = make(map[int]ListenInfo)
			}
			processMap[ip][port] = processName
			listenInfoMap[ip][port] = ListenInfo{
				Port:          port,
				ListenAddress: listenAddr,
				ProcessName:   processName,
			}
			log.Printf("nsenter ss: pod %s/%s IP %s port %d -> process %q (listen: %s)", pod.Namespace, pod.Name, ip, port, processName, listenAddr)
		}
	}

	return processMap, listenInfoMap, nil
}
