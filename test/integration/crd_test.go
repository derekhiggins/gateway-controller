package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// validProxySpec is the smallest spec the CRD admits. The rejection cases
// below each break one field of it, so that a failure names the constraint
// that is missing rather than any of the others.
func validProxySpec() praxisv1alpha1.ProxySpec {
	return praxisv1alpha1.ProxySpec{
		Image: "example.com/praxis:latest",
		Listeners: []praxisv1alpha1.Listener{
			{Name: "http", Port: 8080},
		},
	}
}

func validCluster(name string) praxisv1alpha1.ProxyCluster {
	return praxisv1alpha1.ProxyCluster{
		Name:      name,
		Endpoints: []praxisv1alpha1.ClusterEndpoint{{Address: "backend:8080"}},
	}
}

var _ = Describe("Proxy CRD", func() {
	It("accepts a minimal valid Proxy and reads it back", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "valid-",
				Namespace:    "default",
			},
			Spec: validProxySpec(),
		}

		Expect(k8sClient.Create(ctx, proxy)).To(Succeed(), "a minimal valid Proxy should be admitted")

		// Register cleanup immediately to ensure deletion on all test exit paths.
		// NotFound is ignored: cleanup asserts the object is gone, not that this
		// call is the one that removed it.
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		Expect(got.Spec.Image).To(Equal("example.com/praxis:latest"))
	})

	// A structural schema prunes status fields it does not declare, so a
	// submitted status carrying more than the schema — from any writer —
	// comes back without the undeclared fields. The read-back proves the
	// pruning, not just that the write was accepted.
	It("prunes status fields the schema does not declare", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "prune-status-",
				Namespace:    "default",
			},
			Spec: validProxySpec(),
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		// A raw merge patch carries no resource-version precondition, so the
		// controller's concurrent status writes cannot conflict with it.
		patch := client.RawPatch(types.MergePatchType, []byte(
			`{"status":{"listeners":[{"name":"http","chainOrder":["main"]}],"availableFilters":["rate_limit"]}}`))
		Expect(k8sClient.Status().Patch(ctx, proxy, patch)).To(Succeed())

		// The patch was accepted, so the fields reached the apiserver; reading
		// them back absent proves the schema pruned them rather than stored them.
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind("Proxy"))
		Eventually(func(gom Gomega) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			_, listeners, err := unstructured.NestedFieldNoCopy(got.Object, "status", "listeners")
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(listeners).To(BeFalse(), "status.listeners must be pruned")
			_, filters, err := unstructured.NestedFieldNoCopy(got.Object, "status", "availableFilters")
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(filters).To(BeFalse(), "status.availableFilters must be pruned")
		}).Should(Succeed())
	})

	It("rejects a Proxy with a missing image field", func(ctx context.Context) {
		proxy := &unstructured.Unstructured{}
		proxy.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind("Proxy"))
		proxy.SetNamespace("default")
		proxy.SetGenerateName("no-image-")

		spec := map[string]any{
			"listeners": []map[string]any{
				{
					"name": "http",
					"port": 8080,
				},
			},
		}
		proxy.Object["spec"] = spec

		err := k8sClient.Create(ctx, proxy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject a Proxy with a missing image field")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a schema validation error for missing image, got: %v", err)
	})

	It("rejects a Proxy with a listener missing a port", func(ctx context.Context) {
		proxy := &unstructured.Unstructured{}
		proxy.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind("Proxy"))
		proxy.SetNamespace("default")
		proxy.SetGenerateName("no-port-")

		spec := map[string]any{
			"image": "example.com/praxis:latest",
			"listeners": []map[string]any{
				{
					"name": "http",
					// port is intentionally omitted
				},
			},
		}
		proxy.Object["spec"] = spec

		err := k8sClient.Create(ctx, proxy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject a Proxy with a missing listener port")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a schema validation error for missing port, got: %v", err)
	})

	// These assert that the validation markers on the Go types reached the
	// generated schema, which is the part that can silently regress.
	DescribeTable("rejects an invalid Proxy",
		func(ctx context.Context, name string, breakSpec func(*praxisv1alpha1.ProxySpec)) {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "default",
				},
				Spec: validProxySpec(),
			}
			breakSpec(&proxy.Spec)

			err := k8sClient.Create(ctx, proxy)
			Expect(err).To(HaveOccurred(), "the apiserver should have rejected this Proxy")
			// Asserted specifically, so the case cannot pass on an unrelated
			// failure such as a name collision.
			Expect(apierrors.IsInvalid(err)).To(BeTrue(),
				"expected a schema validation error, got: %v", err)
		},
		Entry("an empty image", "empty-image",
			func(spec *praxisv1alpha1.ProxySpec) { spec.Image = "" }),
		// listeners has no omitempty, so these two reach the apiserver as
		// null and as [], and fail different parts of the schema.
		Entry("null listeners", "null-listeners",
			func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners = nil }),
		Entry("an empty listener list", "empty-listeners",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners = []praxisv1alpha1.Listener{}
			}),
		Entry("a listener with an empty name", "empty-listener-name",
			func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners[0].Name = "" }),
		Entry("duplicate listener names", "duplicate-listener-names",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners = append(spec.Listeners, praxisv1alpha1.Listener{
					Name: "http",
					Port: 8081,
				})
			}),
		Entry("a listener port below the minimum", "port-too-low",
			func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners[0].Port = 0 }),
		Entry("a listener port above the maximum", "port-too-high",
			func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners[0].Port = 65536 }),
		Entry("a filter entry with neither ref nor inlineFilter", "no-ref-no-inline",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{
						{Name: "empty"},
					},
				}}
			}),
		Entry("a listener name exceeding 15 characters", "long-listener-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners[0].Name = "this-name-is-too-long"
			}),
		Entry("a listener name with invalid characters", "bad-listener-chars",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners[0].Name = "UPPER"
			}),
		// Listener names flow verbatim into container and Service port
		// names, so they must satisfy Kubernetes port-name validation
		// (an IANA service name, RFC 6335), not just the DNS-label-ish
		// shape the previous pattern checked.
		Entry("a listener name with no letters", "numeric-listener-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners[0].Name = "123"
			}),
		Entry("a listener name with consecutive hyphens", "double-hyphen-listener-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Listeners[0].Name = "http--api"
			}),
		Entry("a listener bindAddress that is a hostname", "hostname-bind",
			func(spec *praxisv1alpha1.ProxySpec) {
				bind := "listener.example.com"
				spec.Listeners[0].BindAddress = &bind
			}),
		Entry("a listener bindAddress with an out-of-range IPv4 octet", "bad-ipv4-bind",
			func(spec *praxisv1alpha1.ProxySpec) {
				bind := "999.1.2.3"
				spec.Listeners[0].BindAddress = &bind
			}),
		Entry("a listener bindAddress with a single IPv6 group", "short-ipv6-bind",
			func(spec *praxisv1alpha1.ProxySpec) {
				bind := "fd00"
				spec.Listeners[0].BindAddress = &bind
			}),
		Entry("a listener bindAddress with repeated IPv6 compression", "double-compression-bind",
			func(spec *praxisv1alpha1.ProxySpec) {
				bind := "fd00:::1"
				spec.Listeners[0].BindAddress = &bind
			}),
		Entry("a file reference setting both secretRef and configMapRef", "file-both-refs",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{
							Type: "auth",
							Files: []praxisv1alpha1.FileReference{{
								Name:         "creds",
								SecretRef:    &praxisv1alpha1.FileSourceRef{Name: "a-secret"},
								ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"},
							}},
						},
					}},
				}}
			}),
		Entry("a file reference setting neither secretRef nor configMapRef", "file-no-refs",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{
							Type: "auth",
							Files: []praxisv1alpha1.FileReference{{
								Name: "creds",
							}},
						},
					}},
				}}
			}),
		Entry("duplicate file reference names in one files list", "file-duplicate-names",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{
							Type: "auth",
							Files: []praxisv1alpha1.FileReference{
								{Name: "creds", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "a-secret"}},
								{Name: "creds", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"}},
							},
						},
					}},
				}}
			}),
		Entry("a file reference name that is not a DNS-1123 label", "file-bad-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name: "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{
							Type: "auth",
							Files: []praxisv1alpha1.FileReference{{
								Name:      "Bad_Name",
								SecretRef: &praxisv1alpha1.FileSourceRef{Name: "a-secret"},
							}},
						},
					}},
				}}
			}),
		// The chain name is interpolated into per-chain mount paths, so a name
		// carrying path separators must be rejected at admission rather than
		// escaping the filter-chains root at projection time.
		Entry("a filter chain name that is not a DNS-1123 label", "chain-bad-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
					Name: "../escape",
					Filters: []praxisv1alpha1.FilterEntry{{
						Name:         "inline",
						InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth"},
					}},
				}}
			}),
		Entry("a cluster with an empty name", "cluster-empty-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Clusters = []praxisv1alpha1.ProxyCluster{validCluster("")}
			}),
		Entry("a cluster name with invalid characters", "cluster-bad-name",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Clusters = []praxisv1alpha1.ProxyCluster{validCluster("a.b")}
			}),
		Entry("duplicate cluster names", "cluster-duplicate-names",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Clusters = []praxisv1alpha1.ProxyCluster{validCluster("backend"), validCluster("backend")}
			}),
		Entry("a cluster without endpoints", "cluster-no-endpoints",
			func(spec *praxisv1alpha1.ProxySpec) {
				spec.Clusters = []praxisv1alpha1.ProxyCluster{{Name: "backend"}}
			}),
		Entry("a cluster with an empty endpoint list", "cluster-empty-endpoints",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.Endpoints = []praxisv1alpha1.ClusterEndpoint{}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("duplicate cluster endpoint addresses", "cluster-duplicate-endpoints",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.Endpoints = append(c.Endpoints, c.Endpoints[0])
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a cluster endpoint address without a port", "cluster-endpoint-no-port",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.Endpoints[0].Address = "backend"
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a cluster endpoint weight above the maximum", "cluster-weight-too-high",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.Endpoints[0].Weight = new(int32(1001))
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a zero cluster timeout", "cluster-zero-timeout",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.ReadTimeoutMs = new(int32(0))
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a connection timeout above the total connection timeout", "cluster-connect-over-total",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.ConnectionTimeoutMs = new(int32(2000))
				c.TotalConnectionTimeoutMs = new(int32(1000))
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a cluster authority setting both value and from", "cluster-authority-both",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.HTTP = &praxisv1alpha1.ClusterHTTP{Authority: &praxisv1alpha1.ClusterAuthority{
					Value: new("api.example.com"),
					From:  new(praxisv1alpha1.AuthoritySourceEndpoint),
				}}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a cluster authority setting neither value nor from", "cluster-authority-none",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.HTTP = &praxisv1alpha1.ClusterHTTP{Authority: &praxisv1alpha1.ClusterAuthority{}}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("an unknown cluster HTTP version", "cluster-bad-http-version",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.HTTP = &praxisv1alpha1.ClusterHTTP{Version: new(praxisv1alpha1.HTTPVersion("http3"))}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a non-canonical cluster application protocol", "cluster-bad-app-protocol",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.HTTP = &praxisv1alpha1.ClusterHTTP{ApplicationProtocol: new("OpenAI")}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
		Entry("a relative cluster base path", "cluster-relative-base-path",
			func(spec *praxisv1alpha1.ProxySpec) {
				c := validCluster("backend")
				c.HTTP = &praxisv1alpha1.ClusterHTTP{BasePath: new("v1")}
				spec.Clusters = []praxisv1alpha1.ProxyCluster{c}
			}),
	)

	// Cluster config is schemaless, so only a read-back proves nested
	// fields survive pruning; typed fields are read back alongside it.
	It("persists cluster fields and nested config", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "clusters-",
				Namespace:    "default",
			},
			Spec: validProxySpec(),
		}
		const config = `{"load_balancer_strategy":{"ring_hash":{"virtual_nodes":5}},"health_check":{"interval_ms":1000}}`
		cluster := praxisv1alpha1.ProxyCluster{
			Name: "summarizer",
			Endpoints: []praxisv1alpha1.ClusterEndpoint{{
				Address:  "sim:8000",
				Weight:   new(int32(2)),
				Metadata: map[string]string{"tier": "a"},
				Priority: new(int32(1)),
				Zone:     new("z1"),
			}},
			HTTP: &praxisv1alpha1.ClusterHTTP{
				Authority:           &praxisv1alpha1.ClusterAuthority{From: new(praxisv1alpha1.AuthoritySourceEndpoint)},
				ApplicationProtocol: new("openai_chat_completions"),
				InputModalities:     []praxisv1alpha1.InputModality{praxisv1alpha1.InputModalityText},
				Version:             new(praxisv1alpha1.HTTPVersionH2),
				BasePath:            new("/v1"),
			},
			TLS:                     &praxisv1alpha1.ClusterTLS{},
			ReadTimeoutMs:           new(int32(300000)),
			MaxConnections:          new(int32(10)),
			TrustedPrivateEndpoints: []string{"sim"},
			Config:                  &runtime.RawExtension{Raw: []byte(config)},
		}
		proxy.Spec.Clusters = []praxisv1alpha1.ProxyCluster{cluster}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		Expect(got.Spec.Clusters).To(HaveLen(1))
		gotCluster := got.Spec.Clusters[0]
		Expect(gotCluster.Config).NotTo(BeNil())
		Expect(gotCluster.Config.Raw).To(MatchJSON(config))
		// An empty tls object enables TLS, so it must survive the round trip.
		Expect(gotCluster.TLS).NotTo(BeNil())
		gotCluster.Config, cluster.Config = nil, nil
		Expect(gotCluster).To(Equal(cluster))
	})

	// These cover the file-reference projection shape on an inline filter:
	// exactly one of secretRef/configMapRef, optionally scoped to one key.
	DescribeTable("accepts a valid Proxy with inline filter file references",
		func(ctx context.Context, name string, files []praxisv1alpha1.FileReference) {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "default",
				},
				Spec: validProxySpec(),
			}
			proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
				Name: "chain",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "inline",
					InlineFilter: &praxisv1alpha1.InlineFilter{
						Type:  "auth",
						Files: files,
					},
				}},
			}}

			Expect(k8sClient.Create(ctx, proxy)).To(Succeed(), "a Proxy with these file references should be admitted")

			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
			})
		},
		Entry("a secretRef with a key", "file-secret-key",
			[]praxisv1alpha1.FileReference{{
				Name: "creds",
				SecretRef: &praxisv1alpha1.FileSourceRef{
					Name: "a-secret",
					Key:  new("token"),
				},
			}}),
		Entry("a configMapRef with no key (whole source)", "file-configmap-whole",
			[]praxisv1alpha1.FileReference{{
				Name:         "overlay",
				ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"},
			}}),
	)

	It("rejects a Proxy with a name exceeding 63 characters", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "a234567890b234567890c234567890d234567890e234567890f234567890g2345",
				Namespace: "default",
			},
			Spec: validProxySpec(),
		}
		err := k8sClient.Create(ctx, proxy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject a Proxy with a name > 63 chars")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a validation error, got: %v", err)
	})

	// The controller names the generated Service after the proxy, and
	// Service names must be DNS labels, so a dotted proxy name passes
	// admission only to fail at Service creation.
	It("rejects a Proxy whose name is not a DNS label", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "edge.production",
				Namespace: "default",
			},
			Spec: validProxySpec(),
		}
		err := k8sClient.Create(ctx, proxy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject a Proxy whose name cannot become a Service name")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a validation error, got: %v", err)
	})

	// Verify that valid port boundaries are accepted
	DescribeTable("accepts a valid Proxy with boundary port values",
		func(ctx context.Context, port int32) {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "valid-port-",
					Namespace:    "default",
				},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "example.com/praxis:latest",
					Listeners: []praxisv1alpha1.Listener{
						{Name: "http", Port: port},
					},
				},
			}

			Expect(k8sClient.Create(ctx, proxy)).To(Succeed(), "a Proxy with valid port %d should be admitted", port)

			// Register cleanup
			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
			})
		},
		Entry("minimum valid port", int32(1)),
		Entry("maximum valid port", int32(65535)),
	)

	// bindAddress is documented as an IP literal, and the controller's
	// Service-family selection depends on parsing it, so both families'
	// literal forms must stay admissible — including the IPv6 wildcard
	// the dual-stack logic keys on.
	DescribeTable("accepts a valid Proxy with IP literal bindAddresses",
		func(ctx context.Context, bind string) {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "valid-bind-",
					Namespace:    "default",
				},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "example.com/praxis:latest",
					Listeners: []praxisv1alpha1.Listener{
						{Name: "http", Port: 8080, BindAddress: &bind},
					},
				},
			}

			Expect(k8sClient.Create(ctx, proxy)).To(Succeed(), "a Proxy with bindAddress %q should be admitted", bind)

			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
			})
		},
		Entry("IPv4 wildcard", "0.0.0.0"),
		Entry("IPv4 loopback", "127.0.0.1"),
		Entry("IPv6 wildcard", "::"),
		Entry("IPv6 loopback", "::1"),
		Entry("IPv6 literal", "fd00::1"),
		Entry("full IPv6 literal", "2001:db8:1:2:3:4:5:6"),
	)

	// Listener names are used verbatim as container and Service port
	// names, so the pattern must admit exactly the names Kubernetes
	// port-name validation accepts: IANA service names (RFC 6335) —
	// lowercase letters and digits with single non-edge hyphens and at
	// least one letter.
	DescribeTable("accepts a valid Proxy with port-compatible listener names",
		func(ctx context.Context, name string) {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "valid-listener-",
					Namespace:    "default",
				},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "example.com/praxis:latest",
					Listeners: []praxisv1alpha1.Listener{
						{Name: name, Port: 8080},
					},
				},
			}

			Expect(k8sClient.Create(ctx, proxy)).To(Succeed(), "a Proxy with listener name %q should be admitted", name)

			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
			})
		},
		Entry("a single letter", "a"),
		Entry("letters and digits", "http1"),
		Entry("a leading digit with a letter", "1http"),
		Entry("a hyphenated name", "http-api"),
		Entry("a hyphenated name with digits", "a-1"),
	)
})

var _ = Describe("Policy CRD", func() {
	It("accepts a Policy with a unique set of file references", func(ctx context.Context) {
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "valid-files-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
				Files: []praxisv1alpha1.FileReference{
					{Name: "creds", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "a-secret", Key: new("token")}},
					{Name: "overlay", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"}},
				},
			},
		}

		Expect(k8sClient.Create(ctx, policy)).To(Succeed(), "a Policy with unique file reference names should be admitted")

		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
		})
	})

	It("rejects a Policy with duplicate file reference names", func(ctx context.Context) {
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "dup-files-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
				Files: []praxisv1alpha1.FileReference{
					{Name: "creds", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "a-secret"}},
					{Name: "creds", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"}},
				},
			},
		}

		err := k8sClient.Create(ctx, policy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject a Policy with duplicate file reference names")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a schema validation error for duplicate file reference names, got: %v", err)
	})

	It("rejects a Policy file reference with both secretRef and configMapRef set", func(ctx context.Context) {
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "both-refs-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
				Files: []praxisv1alpha1.FileReference{
					{
						Name:         "creds",
						SecretRef:    &praxisv1alpha1.FileSourceRef{Name: "a-secret"},
						ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "a-configmap"},
					},
				},
			},
		}

		err := k8sClient.Create(ctx, policy)
		Expect(err).To(HaveOccurred(), "the apiserver should reject both secretRef and configMapRef set")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"expected a schema validation error, got: %v", err)
	})
})
