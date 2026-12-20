package conversion

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	endpointconversionv1alpha1 "github.com/appthrust/dns-api/pkg/go/api/endpoint/conversion/v1alpha1"
	endpointv1alpha1 "github.com/appthrust/dns-api/pkg/go/api/endpoint/v1alpha1"
	route53v1alpha1 "github.com/appthrust/dns-api/pkg/go/api/route53/v1alpha1"
	"github.com/miekg/dns"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const elbName = "k8s-public-123456.ap-northeast-1.elb.amazonaws.com."

func elbHandler(t *testing.T, name, ipv4, ipv6 string) *Handler {
	t.Helper()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{PacketConn: socket, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		reply := new(dns.Msg).SetReply(r)
		reply.RecursionAvailable = true
		q := r.Question[0]
		if q.Name != name {
			t.Errorf("ELB lookup = %q, want %q", q.Name, name)
		}
		header := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 60}
		switch {
		case q.Qtype == dns.TypeA && ipv4 != "":
			reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.ParseIP(ipv4)}}
		case q.Qtype == dns.TypeAAAA && ipv6 == "REFUSED":
			reply.Rcode = dns.RcodeRefused
		case q.Qtype == dns.TypeAAAA && ipv6 != "":
			reply.Answer = []dns.RR{&dns.AAAA{Hdr: header, AAAA: net.ParseIP(ipv6)}}
		}
		if err := w.WriteMsg(reply); err != nil {
			t.Error(err)
		}
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	h := NewHandler()
	h.resolver.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, socket.LocalAddr().String())
	}
	return h
}

func TestHandlerConvertsIPv4ELBHostnameToAliasAOnly(t *testing.T) {
	review := endpointconversionv1alpha1.EndpointRecordSetConversion{
		TypeMeta: metav1.TypeMeta{APIVersion: GroupName + "/" + Version, Kind: "EndpointRecordSetConversion"},
		Spec: endpointconversionv1alpha1.EndpointRecordSetConversionSpec{
			UID: "request-1",
			Input: endpointv1alpha1.EndpointRecordSetConversionInput{
				Hostname: "api.example.com",
				Name:     "api",
				Zone:     endpointv1alpha1.EndpointRecordSetConversionZone{DomainName: "example.com"},
				Targets: []endpointv1alpha1.EndpointTarget{{
					Type:  endpointv1alpha1.EndpointTargetTypeHostname,
					Value: "k8s-public-123456.ap-northeast-1.elb.amazonaws.com",
				}},
			},
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/apis/"+GroupName+"/"+Version+"/"+Resource, bytes.NewReader(body))
	response := httptest.NewRecorder()

	elbHandler(t, elbName, "192.0.2.5", "").ServeHTTP(response, request)

	if response.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var got endpointconversionv1alpha1.EndpointRecordSetConversion
	if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Status.UID != "request-1" {
		t.Fatalf("uid = %q, want request-1", got.Status.UID)
	}
	if got.Status.Result.Status != "Success" {
		t.Fatalf("result = %#v, want success", got.Status.Result)
	}
	if got.Status.Output == nil || len(got.Status.Output.Fragments) != 1 || got.Status.Output.Fragments[0].Type != endpointv1alpha1.EndpointRecordSetTypeA {
		t.Fatalf("fragments = %#v, want A only", got.Status.Output)
	}
	if got.Status.Output.Fragments[0].TTL != nil || got.Status.Output.Fragments[0].CNAME != nil {
		t.Fatalf("A fragment = %#v, want no ttl and no cname", got.Status.Output.Fragments[0])
	}
	var options route53v1alpha1.Route53RecordSetOptions
	if err := json.Unmarshal(got.Status.Output.Fragments[0].Options.Raw, &options); err != nil {
		t.Fatalf("decode options: %v", err)
	}
	if options.Alias == nil ||
		options.Alias.DNSName != elbName ||
		options.Alias.HostedZoneID != "Z14GRHDCWA56QT" ||
		!options.Alias.EvaluateTargetHealth {
		t.Fatalf("alias = %#v", options.Alias)
	}
}

func TestConvertELBHostnameToCNAMEWhenRequestedForAdoption(t *testing.T) {
	fragments, result := NewHandler().convertEndpoint(t.Context(), endpointv1alpha1.EndpointRecordSetConversionInput{
		Hostname:            "api.example.com",
		Name:                "api",
		Zone:                endpointv1alpha1.EndpointRecordSetConversionZone{DomainName: "example.com"},
		PreferredRecordType: endpointv1alpha1.EndpointRecordSetTypeCNAME,
		Targets: []endpointv1alpha1.EndpointTarget{{
			Type:  endpointv1alpha1.EndpointTargetTypeHostname,
			Value: "k8s-public-123456.ap-northeast-1.elb.amazonaws.com",
		}},
	})
	if result.Status != "Success" || len(fragments) != 1 {
		t.Fatalf("conversion = (%#v, %#v)", fragments, result)
	}
	if fragments[0].Type != endpointv1alpha1.EndpointRecordSetTypeCNAME ||
		fragments[0].CNAME == nil ||
		fragments[0].CNAME.Target != "k8s-public-123456.ap-northeast-1.elb.amazonaws.com" ||
		fragments[0].TTL == nil || *fragments[0].TTL != 60 {
		t.Fatalf("CNAME fragment = %#v", fragments[0])
	}
}

func TestConvertOrganizationApexAndWildcardToAliasAAndAAAA(t *testing.T) {
	h := elbHandler(t, elbName, "192.0.2.5", "2001:db8::5")
	for _, recordName := range []string{"reo", "*.reo"} {
		t.Run(recordName, func(t *testing.T) {
			fragments, result := h.convertEndpoint(t.Context(), endpointv1alpha1.EndpointRecordSetConversionInput{
				Hostname: recordName + ".appthrust.app",
				Name:     recordName,
				Zone:     endpointv1alpha1.EndpointRecordSetConversionZone{DomainName: "appthrust.app"},
				Targets: []endpointv1alpha1.EndpointTarget{{
					Type:  endpointv1alpha1.EndpointTargetTypeHostname,
					Value: "k8s-public-123456.ap-northeast-1.elb.amazonaws.com",
				}},
			})
			if result.Status != "Success" || len(fragments) != 2 {
				t.Fatalf("conversion = (%#v, %#v), want two successful fragments", fragments, result)
			}
			if fragments[0].Name != recordName || fragments[0].Type != endpointv1alpha1.EndpointRecordSetTypeA || fragments[1].Name != recordName || fragments[1].Type != endpointv1alpha1.EndpointRecordSetTypeAAAA {
				t.Fatalf("fragments = %#v, want %s A/AAAA", fragments, recordName)
			}
			for _, fragment := range fragments {
				var options route53v1alpha1.Route53RecordSetOptions
				if err := json.Unmarshal(fragment.Options.Raw, &options); err != nil {
					t.Fatalf("decode %s options: %v", fragment.Type, err)
				}
				if options.Alias == nil || options.Alias.DNSName != "dualstack.k8s-public-123456.ap-northeast-1.elb.amazonaws.com." || options.Alias.HostedZoneID != "Z14GRHDCWA56QT" {
					t.Fatalf("%s alias = %#v", fragment.Type, options.Alias)
				}
			}
		})
	}
}

func TestELBAliasAddressFamilies(t *testing.T) {
	const nlb = "k8s-public-123456.elb.ap-northeast-1.amazonaws.com."
	for _, tc := range []struct {
		name, input, lookup, ipv4, ipv6, alias, types string
	}{
		{"prefixed IPv4 only", "DUALSTACK." + elbName, elbName, "192.0.2.5", "", elbName, "A"},
		{"prefixed dualstack", "dualstack." + elbName, elbName, "192.0.2.5", "2001:db8::5", "dualstack." + elbName, "A AAAA"},
		{"IPv6 only", elbName, elbName, "", "2001:db8::5", "dualstack." + elbName, "AAAA"},
		{"DNS64", elbName, elbName, "192.0.2.5", "64:ff9b::c000:205", elbName, "A"},
		{"dualstack NLB", nlb, nlb, "192.0.2.5", "2001:db8::5", nlb, "A AAAA"},
		{"IPv4 NLB", nlb, nlb, "192.0.2.5", "", nlb, "A"},
		{"partial failure", elbName, elbName, "192.0.2.5", "REFUSED", "", ""},
		{"no answers", elbName, elbName, "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := elbHandler(t, tc.lookup, tc.ipv4, tc.ipv6)
			fragments, result := h.convertEndpoint(t.Context(), endpointv1alpha1.EndpointRecordSetConversionInput{
				Name:    "api",
				Targets: []endpointv1alpha1.EndpointTarget{{Type: endpointv1alpha1.EndpointTargetTypeHostname, Value: tc.input}},
			})
			if tc.types == "" {
				if len(fragments) != 0 || result.Status != "Failure" || !result.Retryable {
					t.Fatalf("want retry without replacing previous records, got %#v, %#v", fragments, result)
				}
				return
			}
			var types []string
			for _, fragment := range fragments {
				types = append(types, string(fragment.Type))
				var options route53v1alpha1.Route53RecordSetOptions
				if err := json.Unmarshal(fragment.Options.Raw, &options); err != nil || options.Alias == nil || options.Alias.DNSName != tc.alias {
					t.Fatalf("alias = %#v, err = %v, want %s", options.Alias, err, tc.alias)
				}
			}
			if result.Status != "Success" || strings.Join(types, " ") != tc.types {
				t.Fatalf("conversion = %#v, types = %v, want %s", result, types, tc.types)
			}
		})
	}
}

func TestHandlerRejectsUnknownHostnameTarget(t *testing.T) {
	review := endpointconversionv1alpha1.EndpointRecordSetConversion{
		Spec: endpointconversionv1alpha1.EndpointRecordSetConversionSpec{
			UID: "request-1",
			Input: endpointv1alpha1.EndpointRecordSetConversionInput{
				Hostname: "api.example.com",
				Name:     "api",
				Zone:     endpointv1alpha1.EndpointRecordSetConversionZone{DomainName: "example.com"},
				Targets: []endpointv1alpha1.EndpointTarget{{
					Type:  endpointv1alpha1.EndpointTargetTypeHostname,
					Value: "lb.example.net",
				}},
			},
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/apis/"+GroupName+"/"+Version+"/"+Resource, bytes.NewReader(body))
	response := httptest.NewRecorder()

	NewHandler().ServeHTTP(response, request)

	if response.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var got endpointconversionv1alpha1.EndpointRecordSetConversion
	if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Status.Result.Status != "Failure" || got.Status.Result.Reason != "UnsupportedTarget" {
		t.Fatalf("result = %#v, want UnsupportedTarget failure", got.Status.Result)
	}
	if got.Status.Output != nil && len(got.Status.Output.Fragments) != 0 {
		t.Fatalf("fragments = %d, want 0", len(got.Status.Output.Fragments))
	}
}
