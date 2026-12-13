// dlna_bridge.go — Minimal zero-dependency UPnP/DLNA MediaRenderer bridge for MPD.
// Advertises an Echo Show 5 speaker via SSDP (urn:schemas-upnp-org:device:MediaRenderer:1)
// and forwards AVTransport:1 & RenderingControl:1 SOAP commands to MPD (127.0.0.1:6600).
package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const ssdpAddr = "239.255.255.250:1900"

type Bridge struct {
	name     string
	uuid     string
	ip       string
	port     int
	mpdAddr  string
	bootID   int64
	mu       sync.Mutex
	curURI   string
	curMeta  string
	muted    bool
	lastVol  int
	seenMu   sync.Mutex
	lastSeen map[string]time.Time
}

func localIPv4() string {
	// Prefer UDP route lookup (no packets sent)
	if conn, err := net.Dial("udp4", "192.168.68.1:80"); err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			return addr.IP.String()
		}
	}
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if strings.HasPrefix(ifc.Name, "tailscale") || strings.HasPrefix(ifc.Name, "tun") {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				return ipn.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func ifaceForIP(ip string) *net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for i := range ifaces {
		ifc := &ifaces[i]
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && ipn.IP.String() == ip {
				return ifc
			}
		}
	}
	return nil
}

func makeUUID(name string) string {
	h := sha1.Sum([]byte("echo-audio-hub-dlna:" + name))
	x := hex.EncodeToString(h[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", x[0:8], x[8:12], x[12:16], x[16:20], x[20:32])
}

func (b *Bridge) mpdCmd(cmds ...string) (map[string]string, error) {
	conn, err := net.DialTimeout("tcp", b.mpdAddr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	r := bufio.NewReader(conn)
	if _, err := r.ReadString('\n'); err != nil {
		return nil, err
	}

	res := make(map[string]string)
	for _, c := range cmds {
		if _, err := fmt.Fprintf(conn, "%s\n", c); err != nil {
			return nil, err
		}
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return res, err
			}
			line = strings.TrimSpace(line)
			if line == "OK" {
				break
			}
			if strings.HasPrefix(line, "ACK ") {
				return res, fmt.Errorf("mpd: %s", line)
			}
			if idx := strings.IndexByte(line, ':'); idx > 0 {
				k := strings.TrimSpace(line[:idx])
				v := strings.TrimSpace(line[idx+1:])
				res[k] = v
			}
		}
	}
	return res, nil
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;")
	return r.Replace(s)
}

var tagRe = func(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)<(?:\w+:)?` + name + `[^>]*>(.*?)</(?:\w+:)?` + name + `>`)
}

func extractTag(body, name string) string {
	m := tagRe(name).FindStringSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	u := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&apos;", "'")
	return strings.TrimSpace(u.Replace(m[1]))
}

func soapResp(w http.ResponseWriter, service, action, inner string) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:%sResponse xmlns:u="%s">
      %s
    </u:%sResponse>
  </s:Body>
</s:Envelope>`, action, service, inner, action)
}

func (b *Bridge) friendlyName() string {
	if strings.HasSuffix(b.name, "(DLNA)") {
		return b.name
	}
	return b.name + " (DLNA)"
}

func (b *Bridge) deviceXML() string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0" configId="1">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <device>
    <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
    <friendlyName>%s</friendlyName>
    <manufacturer>blattfam</manufacturer>
    <modelName>Echo Audio Hub</modelName>
    <UDN>uuid:%s</UDN>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
        <SCPDURL>/avtransport.xml</SCPDURL>
        <controlURL>/control/avtransport</controlURL>
        <eventSubURL>/event/avtransport</eventSubURL>
      </service>
      <service>
        <serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:RenderingControl</serviceId>
        <SCPDURL>/renderingcontrol.xml</SCPDURL>
        <controlURL>/control/renderingcontrol</controlURL>
        <eventSubURL>/event/renderingcontrol</eventSubURL>
      </service>
      <service>
        <serviceType>urn:schemas-upnp-org:service:ConnectionManager:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:ConnectionManager</serviceId>
        <SCPDURL>/connectionmanager.xml</SCPDURL>
        <controlURL>/control/connectionmanager</controlURL>
        <eventSubURL>/event/connectionmanager</eventSubURL>
      </service>
    </serviceList>
  </device>
</root>`, xmlEscape(b.friendlyName()), b.uuid)
}

const avtSCPD = `<?xml version="1.0" encoding="utf-8"?>
<scpd xmlns="urn:schemas-upnp-org:service-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <actionList>
    <action>
      <name>SetAVTransportURI</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>CurrentURI</name><direction>in</direction><relatedStateVariable>AVTransportURI</relatedStateVariable></argument>
        <argument><name>CurrentURIMetaData</name><direction>in</direction><relatedStateVariable>AVTransportURIMetaData</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>Play</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Speed</name><direction>in</direction><relatedStateVariable>TransportPlaySpeed</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>Pause</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>Stop</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>Seek</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Unit</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_SeekMode</relatedStateVariable></argument>
        <argument><name>Target</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_SeekTarget</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetTransportInfo</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>CurrentTransportState</name><direction>out</direction><relatedStateVariable>TransportState</relatedStateVariable></argument>
        <argument><name>CurrentTransportStatus</name><direction>out</direction><relatedStateVariable>TransportStatus</relatedStateVariable></argument>
        <argument><name>CurrentSpeed</name><direction>out</direction><relatedStateVariable>TransportPlaySpeed</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetPositionInfo</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Track</name><direction>out</direction><relatedStateVariable>CurrentTrack</relatedStateVariable></argument>
        <argument><name>TrackDuration</name><direction>out</direction><relatedStateVariable>CurrentTrackDuration</relatedStateVariable></argument>
        <argument><name>TrackMetaData</name><direction>out</direction><relatedStateVariable>CurrentTrackMetaData</relatedStateVariable></argument>
        <argument><name>TrackURI</name><direction>out</direction><relatedStateVariable>CurrentTrackURI</relatedStateVariable></argument>
        <argument><name>RelTime</name><direction>out</direction><relatedStateVariable>RelativeTimePosition</relatedStateVariable></argument>
        <argument><name>AbsTime</name><direction>out</direction><relatedStateVariable>AbsoluteTimePosition</relatedStateVariable></argument>
        <argument><name>RelCount</name><direction>out</direction><relatedStateVariable>RelativeCounterPosition</relatedStateVariable></argument>
        <argument><name>AbsCount</name><direction>out</direction><relatedStateVariable>AbsoluteCounterPosition</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetMediaInfo</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>NrTracks</name><direction>out</direction><relatedStateVariable>NumberOfTracks</relatedStateVariable></argument>
        <argument><name>MediaDuration</name><direction>out</direction><relatedStateVariable>CurrentMediaDuration</relatedStateVariable></argument>
        <argument><name>CurrentURI</name><direction>out</direction><relatedStateVariable>AVTransportURI</relatedStateVariable></argument>
        <argument><name>CurrentURIMetaData</name><direction>out</direction><relatedStateVariable>AVTransportURIMetaData</relatedStateVariable></argument>
        <argument><name>NextURI</name><direction>out</direction><relatedStateVariable>NextAVTransportURI</relatedStateVariable></argument>
        <argument><name>NextURIMetaData</name><direction>out</direction><relatedStateVariable>NextAVTransportURIMetaData</relatedStateVariable></argument>
        <argument><name>PlayMedium</name><direction>out</direction><relatedStateVariable>PlaybackStorageMedium</relatedStateVariable></argument>
        <argument><name>RecordMedium</name><direction>out</direction><relatedStateVariable>RecordStorageMedium</relatedStateVariable></argument>
        <argument><name>WriteStatus</name><direction>out</direction><relatedStateVariable>RecordMediumWriteStatus</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetDeviceCapabilities</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>PlayMedia</name><direction>out</direction><relatedStateVariable>PossiblePlaybackStorageMedia</relatedStateVariable></argument>
        <argument><name>RecMedia</name><direction>out</direction><relatedStateVariable>PossibleRecordStorageMedia</relatedStateVariable></argument>
        <argument><name>RecQualityModes</name><direction>out</direction><relatedStateVariable>PossibleRecordQualityModes</relatedStateVariable></argument>
      </argumentList>
    </action>
  </actionList>
  <serviceStateTable>
    <stateVariable sendEvents="no"><name>A_ARG_TYPE_InstanceID</name><dataType>ui4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>A_ARG_TYPE_SeekMode</name><dataType>string</dataType><allowedValueList><allowedValue>REL_TIME</allowedValue></allowedValueList></stateVariable>
    <stateVariable sendEvents="no"><name>A_ARG_TYPE_SeekTarget</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>TransportState</name><dataType>string</dataType><allowedValueList><allowedValue>STOPPED</allowedValue><allowedValue>PLAYING</allowedValue><allowedValue>PAUSED_PLAYBACK</allowedValue></allowedValueList></stateVariable>
    <stateVariable sendEvents="no"><name>TransportStatus</name><dataType>string</dataType><allowedValueList><allowedValue>OK</allowedValue><allowedValue>ERROR_OCCURRED</allowedValue></allowedValueList></stateVariable>
    <stateVariable sendEvents="no"><name>TransportPlaySpeed</name><dataType>string</dataType><allowedValueList><allowedValue>1</allowedValue></allowedValueList></stateVariable>
    <stateVariable sendEvents="no"><name>CurrentTrack</name><dataType>ui4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>CurrentTrackDuration</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>CurrentTrackMetaData</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>CurrentTrackURI</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>RelativeTimePosition</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>AbsoluteTimePosition</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>RelativeCounterPosition</name><dataType>i4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>AbsoluteCounterPosition</name><dataType>i4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>NumberOfTracks</name><dataType>ui4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>CurrentMediaDuration</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>AVTransportURI</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>AVTransportURIMetaData</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>NextAVTransportURI</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>NextAVTransportURIMetaData</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>PlaybackStorageMedium</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>RecordStorageMedium</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>RecordMediumWriteStatus</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>PossiblePlaybackStorageMedia</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>PossibleRecordStorageMedia</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>PossibleRecordQualityModes</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="yes"><name>LastChange</name><dataType>string</dataType></stateVariable>
  </serviceStateTable>
</scpd>`

const rcSCPD = `<?xml version="1.0" encoding="utf-8"?>
<scpd xmlns="urn:schemas-upnp-org:service-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <actionList>
    <action>
      <name>GetVolume</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Channel</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_Channel</relatedStateVariable></argument>
        <argument><name>CurrentVolume</name><direction>out</direction><relatedStateVariable>Volume</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>SetVolume</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Channel</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_Channel</relatedStateVariable></argument>
        <argument><name>DesiredVolume</name><direction>in</direction><relatedStateVariable>Volume</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetMute</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Channel</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_Channel</relatedStateVariable></argument>
        <argument><name>CurrentMute</name><direction>out</direction><relatedStateVariable>Mute</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>SetMute</name>
      <argumentList>
        <argument><name>InstanceID</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_InstanceID</relatedStateVariable></argument>
        <argument><name>Channel</name><direction>in</direction><relatedStateVariable>A_ARG_TYPE_Channel</relatedStateVariable></argument>
        <argument><name>DesiredMute</name><direction>in</direction><relatedStateVariable>Mute</relatedStateVariable></argument>
      </argumentList>
    </action>
  </actionList>
  <serviceStateTable>
    <stateVariable sendEvents="no"><name>A_ARG_TYPE_InstanceID</name><dataType>ui4</dataType></stateVariable>
    <stateVariable sendEvents="no"><name>A_ARG_TYPE_Channel</name><dataType>string</dataType><allowedValueList><allowedValue>Master</allowedValue></allowedValueList></stateVariable>
    <stateVariable sendEvents="no"><name>Volume</name><dataType>ui2</dataType><allowedValueRange><minimum>0</minimum><maximum>100</maximum><step>1</step></allowedValueRange></stateVariable>
    <stateVariable sendEvents="no"><name>Mute</name><dataType>boolean</dataType></stateVariable>
    <stateVariable sendEvents="yes"><name>LastChange</name><dataType>string</dataType></stateVariable>
  </serviceStateTable>
</scpd>`

const cmSCPD = `<?xml version="1.0" encoding="utf-8"?>
<scpd xmlns="urn:schemas-upnp-org:service-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <actionList>
    <action>
      <name>GetProtocolInfo</name>
      <argumentList>
        <argument><name>Source</name><direction>out</direction><relatedStateVariable>SourceProtocolInfo</relatedStateVariable></argument>
        <argument><name>Sink</name><direction>out</direction><relatedStateVariable>SinkProtocolInfo</relatedStateVariable></argument>
      </argumentList>
    </action>
    <action>
      <name>GetCurrentConnectionIDs</name>
      <argumentList>
        <argument><name>ConnectionIDs</name><direction>out</direction><relatedStateVariable>CurrentConnectionIDs</relatedStateVariable></argument>
      </argumentList>
    </action>
  </actionList>
  <serviceStateTable>
    <stateVariable sendEvents="yes"><name>SourceProtocolInfo</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="yes"><name>SinkProtocolInfo</name><dataType>string</dataType></stateVariable>
    <stateVariable sendEvents="yes"><name>CurrentConnectionIDs</name><dataType>string</dataType></stateVariable>
  </serviceStateTable>
</scpd>`

func fmtTime(sec float64) string {
	s := int(sec)
	if s < 0 {
		s = 0
	}
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, (s%3600)/60, s%60)
}

func parseTime(s string) int {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0
	}
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	sec, _ := strconv.Atoi(strings.Split(parts[2], ".")[0])
	return h*3600 + m*60 + sec
}

func soapAction(r *http.Request) string {
	h := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
	if idx := strings.LastIndexByte(h, '#'); idx >= 0 {
		return h[idx+1:]
	}
	return h
}

func (b *Bridge) handleAVT(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	body := string(bodyBytes)
	action := soapAction(r)
	svc := "urn:schemas-upnp-org:service:AVTransport:1"

	switch action {
	case "SetAVTransportURI":
		uri := extractTag(body, "CurrentURI")
		meta := extractTag(body, "CurrentURIMetaData")
		b.mu.Lock()
		b.curURI = uri
		b.curMeta = meta
		b.mu.Unlock()
		if uri != "" {
			quoted := `"` + strings.ReplaceAll(uri, `"`, `\"`) + `"`
			if _, err := b.mpdCmd("clear", "add "+quoted); err != nil {
				log.Printf("SetAVTransportURI error: %v", err)
			}
		}
		soapResp(w, svc, action, "")
	case "Play":
		_, _ = b.mpdCmd("play")
		soapResp(w, svc, action, "")
	case "Pause":
		_, _ = b.mpdCmd("pause 1")
		soapResp(w, svc, action, "")
	case "Stop":
		_, _ = b.mpdCmd("stop")
		soapResp(w, svc, action, "")
	case "Seek":
		target := extractTag(body, "Target")
		sec := parseTime(target)
		_, _ = b.mpdCmd(fmt.Sprintf("seekcur %d", sec))
		soapResp(w, svc, action, "")
	case "GetTransportInfo":
		st, _ := b.mpdCmd("status")
		state := "STOPPED"
		switch st["state"] {
		case "play":
			state = "PLAYING"
		case "pause":
			state = "PAUSED_PLAYBACK"
		}
		soapResp(w, svc, action, fmt.Sprintf(
			"<CurrentTransportState>%s</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>",
			state))
	case "GetPositionInfo":
		st, _ := b.mpdCmd("status")
		elapsed, _ := strconv.ParseFloat(st["elapsed"], 64)
		dur, _ := strconv.ParseFloat(st["duration"], 64)
		b.mu.Lock()
		uri := b.curURI
		meta := b.curMeta
		b.mu.Unlock()
		soapResp(w, svc, action, fmt.Sprintf(
			"<Track>1</Track><TrackDuration>%s</TrackDuration><TrackMetaData>%s</TrackMetaData><TrackURI>%s</TrackURI><RelTime>%s</RelTime><AbsTime>%s</AbsTime><RelCount>0</RelCount><AbsCount>0</AbsCount>",
			fmtTime(dur), xmlEscape(meta), xmlEscape(uri), fmtTime(elapsed), fmtTime(elapsed)))
	case "GetMediaInfo":
		b.mu.Lock()
		uri := b.curURI
		meta := b.curMeta
		b.mu.Unlock()
		soapResp(w, svc, action, fmt.Sprintf(
			"<NrTracks>1</NrTracks><MediaDuration>00:00:00</MediaDuration><CurrentURI>%s</CurrentURI><CurrentURIMetaData>%s</CurrentURIMetaData><NextURI></NextURI><NextURIMetaData></NextURIMetaData><PlayMedium>NETWORK</PlayMedium><RecordMedium>NOT_IMPLEMENTED</RecordMedium><WriteStatus>NOT_IMPLEMENTED</WriteStatus>",
			xmlEscape(uri), xmlEscape(meta)))
	case "GetDeviceCapabilities":
		soapResp(w, svc, action, "<PlayMedia>NETWORK</PlayMedia><RecMedia>NOT_IMPLEMENTED</RecMedia><RecQualityModes>NOT_IMPLEMENTED</RecQualityModes>")
	default:
		soapResp(w, svc, action, "")
	}
}

func (b *Bridge) handleRC(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	body := string(bodyBytes)
	action := soapAction(r)
	svc := "urn:schemas-upnp-org:service:RenderingControl:1"

	switch action {
	case "GetVolume":
		st, _ := b.mpdCmd("status")
		vol, err := strconv.Atoi(st["volume"])
		if err != nil || vol < 0 {
			vol = b.lastVol
		}
		soapResp(w, svc, action, fmt.Sprintf("<CurrentVolume>%d</CurrentVolume>", vol))
	case "SetVolume":
		v, _ := strconv.Atoi(extractTag(body, "DesiredVolume"))
		if v < 0 {
			v = 0
		}
		if v > 100 {
			v = 100
		}
		b.mu.Lock()
		b.lastVol = v
		b.muted = false
		b.mu.Unlock()
		_, _ = b.mpdCmd(fmt.Sprintf("setvol %d", v))
		soapResp(w, svc, action, "")
	case "GetMute":
		b.mu.Lock()
		m := 0
		if b.muted {
			m = 1
		}
		b.mu.Unlock()
		soapResp(w, svc, action, fmt.Sprintf("<CurrentMute>%d</CurrentMute>", m))
	case "SetMute":
		val := extractTag(body, "DesiredMute")
		mute := val == "1" || strings.EqualFold(val, "true")
		b.mu.Lock()
		b.muted = mute
		restore := b.lastVol
		b.mu.Unlock()
		if mute {
			_, _ = b.mpdCmd("setvol 0")
		} else {
			_, _ = b.mpdCmd(fmt.Sprintf("setvol %d", restore))
		}
		soapResp(w, svc, action, "")
	default:
		soapResp(w, svc, action, "")
	}
}

func (b *Bridge) handleCM(w http.ResponseWriter, r *http.Request) {
	action := soapAction(r)
	svc := "urn:schemas-upnp-org:service:ConnectionManager:1"
	switch action {
	case "GetProtocolInfo":
		sink := strings.Join([]string{
			"http-get:*:audio/mpeg:*",
			"http-get:*:audio/mp3:*",
			"http-get:*:audio/flac:*",
			"http-get:*:audio/x-flac:*",
			"http-get:*:audio/ogg:*",
			"http-get:*:audio/wav:*",
			"http-get:*:audio/x-wav:*",
			"http-get:*:audio/L16:*",
			"http-get:*:application/ogg:*",
		}, ",")
		soapResp(w, svc, action, "<Source></Source><Sink>"+sink+"</Sink>")
	case "GetCurrentConnectionIDs":
		soapResp(w, svc, action, "<ConnectionIDs>0</ConnectionIDs>")
	default:
		soapResp(w, svc, action, "")
	}
}

func (b *Bridge) handleEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method == "SUBSCRIBE" {
		w.Header().Set("SID", "uuid:"+b.uuid)
		w.Header().Set("TIMEOUT", "Second-1800")
	}
	w.WriteHeader(http.StatusOK)
}

func (b *Bridge) ssdpTargets() []struct{ nt, usn string } {
	u := "uuid:" + b.uuid
	return []struct{ nt, usn string }{
		{"upnp:rootdevice", u + "::upnp:rootdevice"},
		{u, u},
		{"urn:schemas-upnp-org:device:MediaRenderer:1", u + "::urn:schemas-upnp-org:device:MediaRenderer:1"},
		{"urn:schemas-upnp-org:service:AVTransport:1", u + "::urn:schemas-upnp-org:service:AVTransport:1"},
		{"urn:schemas-upnp-org:service:RenderingControl:1", u + "::urn:schemas-upnp-org:service:RenderingControl:1"},
		{"urn:schemas-upnp-org:service:ConnectionManager:1", u + "::urn:schemas-upnp-org:service:ConnectionManager:1"},
	}
}

func (b *Bridge) location() string {
	return fmt.Sprintf("http://%s:%d/device.xml", b.ip, b.port)
}

func (b *Bridge) sendNotify(conn *net.UDPConn, target *net.UDPAddr, nts string) {
	loc := b.location()
	for _, t := range b.ssdpTargets() {
		msg := fmt.Sprintf("NOTIFY * HTTP/1.1\r\nHOST: %s\r\nCACHE-CONTROL: max-age=1800\r\nLOCATION: %s\r\nNT: %s\r\nNTS: %s\r\nSERVER: Linux/4.19 UPnP/1.0 EchoAudioHub/1.2\r\nUSN: %s\r\nBOOTID.UPNP.ORG: %d\r\nCONFIGID.UPNP.ORG: 1\r\n\r\n",
			ssdpAddr, loc, t.nt, nts, t.usn, b.bootID)
		_, _ = conn.WriteToUDP([]byte(msg), target)
	}
}

func (b *Bridge) logThrottled(key, msg string) {
	b.seenMu.Lock()
	defer b.seenMu.Unlock()
	if prev, ok := b.lastSeen[key]; ok && time.Since(prev) < 60*time.Second {
		return
	}
	b.lastSeen[key] = time.Now()
	log.Print(msg)
}

func (b *Bridge) runSSDP(stop <-chan struct{}) {
	maddr, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		log.Printf("ssdp resolve error: %v", err)
		return
	}
	ifc := ifaceForIP(b.ip)
	if ifc != nil {
		log.Printf("ssdp: binding multicast to %s (%s)", ifc.Name, b.ip)
	} else {
		log.Printf("ssdp: interface for %s not found, using default", b.ip)
	}
	conn, err := net.ListenMulticastUDP("udp4", ifc, maddr)
	if err != nil {
		log.Printf("ssdp multicast listen error: %v", err)
		return
	}
	defer conn.Close()

	// Dedicated unicast UDP socket bound to LAN IP so M-SEARCH replies always carry src=b.ip
	replyConn := conn
	if uconn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(b.ip), Port: 0}); err == nil {
		replyConn = uconn
		defer uconn.Close()
		log.Printf("ssdp: unicast reply socket bound to %s", uconn.LocalAddr().String())
	} else {
		log.Printf("ssdp: unicast socket fallback to mcast conn: %v", err)
	}

	// Respond to M-SEARCH
	go func() {
		buf := make([]byte, 2048)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := string(buf[:n])
			if !strings.HasPrefix(req, "M-SEARCH ") {
				continue
			}
			st := ""
			for _, line := range strings.Split(req, "\r\n") {
				if strings.HasPrefix(strings.ToUpper(line), "ST:") {
					st = strings.TrimSpace(line[3:])
					break
				}
			}
			loc := b.location()
			date := time.Now().UTC().Format(http.TimeFormat)
			matched := false
			for _, t := range b.ssdpTargets() {
				if st == "ssdp:all" || st == t.nt {
					matched = true
					resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=1800\r\nDATE: %s\r\nEXT:\r\nLOCATION: %s\r\nSERVER: Linux/4.19 UPnP/1.0 EchoAudioHub/1.2\r\nST: %s\r\nUSN: %s\r\nBOOTID.UPNP.ORG: %d\r\nCONFIGID.UPNP.ORG: 1\r\n\r\n",
						date, loc, t.nt, t.usn, b.bootID)
					if _, err := replyConn.WriteToUDP([]byte(resp), raddr); err != nil {
						b.logThrottled("err:"+raddr.IP.String(), fmt.Sprintf("ssdp: reply error to %s: %v", raddr.String(), err))
					}
				}
			}
			if matched {
				b.logThrottled("ms:"+raddr.IP.String()+":"+st, fmt.Sprintf("ssdp: M-SEARCH from %s (ST=%s)", raddr.String(), st))
			}
		}
	}()

	b.sendNotify(conn, maddr, "ssdp:alive")
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			b.sendNotify(conn, maddr, "ssdp:alive")
		case <-stop:
			b.sendNotify(conn, maddr, "ssdp:byebye")
			return
		}
	}
}

func (b *Bridge) serveXML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		b.logThrottled("http:"+host+":"+r.URL.Path, fmt.Sprintf("http: GET %s from %s (%s)", r.URL.Path, host, r.UserAgent()))
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}
}

func main() {
	name := flag.String("name", "Echo Show 5", "DLNA friendly device name")
	port := flag.Int("port", 49152, "HTTP port for UPnP description & SOAP control")
	mpdAddr := flag.String("mpd", "127.0.0.1:6600", "MPD host:port")
	flag.Parse()

	ip := localIPv4()
	b := &Bridge{
		name:     *name,
		uuid:     makeUUID(*name),
		ip:       ip,
		port:     *port,
		mpdAddr:  *mpdAddr,
		bootID:   time.Now().Unix(),
		lastVol:  60,
		lastSeen: make(map[string]time.Time),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/device.xml", b.serveXML(b.deviceXML()))
	mux.HandleFunc("/avtransport.xml", b.serveXML(avtSCPD))
	mux.HandleFunc("/renderingcontrol.xml", b.serveXML(rcSCPD))
	mux.HandleFunc("/connectionmanager.xml", b.serveXML(cmSCPD))
	mux.HandleFunc("/control/avtransport", b.handleAVT)
	mux.HandleFunc("/control/renderingcontrol", b.handleRC)
	mux.HandleFunc("/control/connectionmanager", b.handleCM)
	mux.HandleFunc("/event/", b.handleEvent)

	stop := make(chan struct{})
	go b.runSSDP(stop)

	srv := &http.Server{Addr: fmt.Sprintf(":%d", *port), Handler: mux}
	go func() {
		log.Printf("dlna_bridge: %q at %s -> mpd %s", b.friendlyName(), b.location(), b.mpdAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http error: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	close(stop)
	time.Sleep(200 * time.Millisecond)
	_ = srv.Close()
}
