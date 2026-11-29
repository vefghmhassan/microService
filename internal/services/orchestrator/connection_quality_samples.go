package orchestrator

import (
	"net/netip"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/connectionquality"
)

const cloudflareASN = 13335

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

type qualityNetwork struct {
	asn uint
	isp string
}

func (o *Orchestrator) qualityNetwork(ip string) qualityNetwork {
	addr, err := netip.ParseAddr(ip)
	if err != nil || o.Geo == nil {
		return qualityNetwork{}
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || sharedAddressSpace.Contains(addr) {
		return qualityNetwork{}
	}
	g, ok := o.Geo.Lookup(addr.String())
	if !ok || g.ASN == cloudflareASN {
		return qualityNetwork{}
	}
	return qualityNetwork{asn: g.ASN, isp: g.ISP}
}

type sampleKey struct {
	inbound string
	asn     uint
	bucket  time.Time
}

func (o *Orchestrator) recordQualityAccepted(serverID uint, inventory qualityInventory, seen []seenIP) error {
	byKey := make(map[sampleKey]models.ConnectionSample)
	networks := map[string]qualityNetwork{}
	for _, row := range seen {
		in, ok := inventory.byTag[row.Tag]
		if !ok || row.Conns <= 0 || row.Email != "" && row.Email == in.email {
			continue
		}
		net := qualityNetwork{}
		if !in.proxied {
			var hit bool
			if net, hit = networks[row.IP]; !hit {
				net = o.qualityNetwork(row.IP)
				networks[row.IP] = net
			}
		}
		key := sampleKey{in.key, net.asn, row.Last.UTC().Truncate(connectionquality.BucketSize)}
		sample := byKey[key]
		sample.ServerID, sample.InboundKey, sample.ASN, sample.Bucket, sample.ISP = serverID, key.inbound, key.asn, key.bucket, net.isp
		sample.Accepted += row.Conns
		byKey[key] = sample
	}
	samples := make([]models.ConnectionSample, 0, len(byKey))
	for _, sample := range byKey {
		samples = append(samples, sample)
	}
	return (connectionquality.Store{DB: o.DB}).SaveSamples(samples)
}

func (o *Orchestrator) recordQualityTCP(serverID uint, inventory qualityInventory, peers []ssConn, now time.Time) error {
	type group struct {
		isp   string
		peers []ssConn
	}
	groups := map[sampleKey]group{}
	networks := map[string]qualityNetwork{}
	now = now.UTC()
	bucket := now.Truncate(connectionquality.BucketSize)
	for _, peer := range peers {
		in, ok := inventory.byPort[peer.LocalPort]
		if !ok || !in.tcp || in.proxied || peer.BytesAcked < qualityMinAcked {
			continue
		}
		net, hit := networks[peer.Peer]
		if !hit {
			net = o.qualityNetwork(peer.Peer)
			networks[peer.Peer] = net
		}
		if net.asn == 0 {
			continue
		}
		key := sampleKey{in.key, net.asn, bucket}
		g := groups[key]
		g.isp, g.peers = net.isp, append(g.peers, peer)
		groups[key] = g
	}
	samples := make([]models.ConnectionSample, 0, len(groups))
	for key, group := range groups {
		q := summarize(group.peers)
		samples = append(samples, models.ConnectionSample{
			ServerID: serverID, InboundKey: key.inbound, ASN: key.asn, ISP: group.isp, Bucket: key.bucket,
			TCPAt: &now, TCPSamples: q.Conns, RTTMs: q.RTTMs, Kbps: q.Kbps, RetransPct: q.RetransPct,
		})
	}
	return (connectionquality.Store{DB: o.DB}).SaveSamples(samples)
}
