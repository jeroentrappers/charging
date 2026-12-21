package econtrol

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Shape of the register's DATEX II status publication (trimmed).
const datexStatusFixture = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<d2p:payload xsi:type="egi:EnergyInfrastructureStatusPublication" lang="de" modelBaseVersion="3" profileName="ladestellen.at" profileVersion="5.0.3" xmlns:com="http://datex2.eu/schema/3/common" xmlns:d2p="http://datex2.eu/schema/3/d2Payload" xmlns:egi="http://datex2.eu/schema/3/energyInfrastructure" xmlns:ns3="http://datex2.eu/schema/3/facilities" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <com:publicationTime>2026-12-21T15:02:17.532+01:00</com:publicationTime>
  <egi:energyInfrastructureSiteStatus>
    <ns3:reference targetClass="egi:EnergyInfrastructureSite" id="AT-006-EPI001" version="1"/>
    <egi:energyInfrastructureStationStatus>
      <ns3:reference targetClass="egi:EnergyInfrastructureStation" id="AT-006-EPI001-AT*006*E01" version="1"/>
      <egi:refillPointStatus xsi:type="egi:ElectricChargingPointStatus">
        <ns3:reference targetClass="ElectricChargingPoint" id="AT-006-EPI001-AT*006*E01-rp" version="1"/>
        <egi:status>charging</egi:status>
      </egi:refillPointStatus>
    </egi:energyInfrastructureStationStatus>
    <egi:energyInfrastructureStationStatus>
      <ns3:reference targetClass="egi:EnergyInfrastructureStation" id="AT-006-EPI001-AT*006*E-02" version="1"/>
      <egi:refillPointStatus xsi:type="egi:ElectricChargingPointStatus">
        <ns3:reference targetClass="ElectricChargingPoint" id="AT-006-EPI001-AT*006*E-02-rp" version="1"/>
        <egi:status>available</egi:status>
      </egi:refillPointStatus>
    </egi:energyInfrastructureStationStatus>
  </egi:energyInfrastructureSiteStatus>
</d2p:payload>`

func TestDatexStatuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != datexStatusPath || r.Header.Get("Apikey") != "k" || r.Header.Get("Referer") == "" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(datexStatusFixture))
	}))
	defer srv.Close()
	got, err := New(srv.URL, "k").DatexStatuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"AT*006*E01": "CHARGING", "AT*006*E-02": "AVAILABLE"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: got %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestEvseFromRefillPoint(t *testing.T) {
	for in, want := range map[string]string{
		"AT-002-EJJZ5U89RX0G-AT*002*E2001*5-rp": "AT*002*E2001*5",
		"AT-006-EPI001-AT*006*E-02-rp":          "AT*006*E-02",
		"AT-006-EPI001":                         "",
	} {
		if got := evseFromRefillPoint(in); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}
