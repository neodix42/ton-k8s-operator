package controller

import (
	_ "embed"
	"fmt"
	"net/netip"
	"strconv"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

const (
	dmzPublicIPAnnotation = "ton-k8s-operator.neodix42.io/dmz-public-ip"
	dmzPortsAnnotation    = "ton-k8s-operator.neodix42.io/dmz-ports"
)

//go:embed dmz-entrypoint.py
var dmzEntrypointScript string

func dmzRoutingEnabled(node *tonv1alpha1.TonNode) bool {
	return node.Annotations[dmzPortsAnnotation] == "contiguous"
}

func validateDMZSpec(node *tonv1alpha1.TonNode) string {
	address, hasAddress := node.Annotations[dmzPublicIPAnnotation]
	_, hasMode := node.Annotations[dmzPortsAnnotation]
	if !hasAddress && !hasMode {
		return ""
	}
	ip, err := netip.ParseAddr(address)
	if !dmzRoutingEnabled(node) || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Sprintf("DMZ routing requires %s=contiguous and a public IPv4 in %s", dmzPortsAnnotation, dmzPublicIPAnnotation)
	}
	if node.Spec.Network.PublicIP != "" && node.Spec.Network.PublicIP != address {
		return fmt.Sprintf("spec.network.publicIP conflicts with %s", dmzPublicIPAnnotation)
	}
	offset := int64(desiredReplicas(node)) - 1
	adnlFirst, quicFirst := int64(desiredValidatorPort(node)), int64(desiredQuicPort(node))
	adnlLast, quicLast := adnlFirst+offset, quicFirst+offset
	if adnlLast > 65535 || quicLast > 65535 || (adnlFirst <= quicLast && quicFirst <= adnlLast) {
		return "DMZ ADNL and QUIC port ranges must be disjoint and within 1–65535"
	}
	for _, env := range node.Spec.Env {
		switch env.Name {
		case "PUBLIC_IP", "VALIDATOR_PORT", "QUIC_PORT", "KUBETON_DMZ_POD_NAME":
			return fmt.Sprintf("spec.env %s conflicts with managed DMZ endpoints", env.Name)
		}
	}
	return ""
}

func configureDMZRuntime(node *tonv1alpha1.TonNode, main *corev1.Container) {
	if !dmzRoutingEnabled(node) {
		return
	}
	command, args := main.Command, main.Args
	if len(command) == 0 {
		command = []string{"/opt/mytonctrl/venv/bin/python", "/usr/local/lib/mytonctrl/entrypoint.py"}
		if len(args) == 0 {
			args = []string{"run"}
		}
	}
	main.Env = mergeEnvVars(main.Env, []corev1.EnvVar{
		{Name: "PUBLIC_IP", Value: node.Annotations[dmzPublicIPAnnotation]},
		{Name: "KUBETON_DMZ_POD_NAME", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
		}},
	})
	main.Command = []string{"/opt/mytonctrl/venv/bin/python", "-c", dmzEntrypointScript}
	main.Args = []string{
		node.Name,
		strconv.Itoa(int(desiredValidatorPort(node))),
		strconv.Itoa(int(desiredQuicPort(node))),
	}
	main.Args = append(main.Args, command...)
	main.Args = append(main.Args, args...)
}
