package antwerpen

import (
	"encoding/json"
	"testing"
	"time"
)

const sample = `{"features":[
 {"attributes":{"OBJECTID":1,"Straatnaam":"Van Notenstraat","Huisnummer":"89","Postcode":"2100","Type":"Type2","GISID":"EVChargingStation:BE*TCB*E100004*2","Exploitant":"Total Belgium","AC_DC":"AC","NAAM":"Van Notenstraat 89"},"geometry":{"x":4.4192,"y":51.2162}},
 {"attributes":{"OBJECTID":2,"Straatnaam":"Frankrijklei","Huisnummer":"166","Postcode":"2000","GISID":"OPLAADPT_9345","AC_DC":"AC","NAAM":"Frankrijklei  166","Opmerking":"Parking Nationale Bank"},"geometry":{"x":4.4092,"y":51.2116}},
 {"attributes":{"OBJECTID":3,"Straatnaam":"Francis Wellesplein","Huisnummer":"1","Postcode":"2018","GISID":"OPLAADPT_9345","AC_DC":"AC","NAAM":"Francis Wellesplein 1","Opmerking":"Buurtparking Den Bell"},"geometry":{"x":4.3988,"y":51.2052}},
 {"attributes":{"OBJECTID":4,"Straatnaam":"Blancefloerlaan","Huisnummer":"1","AC_DC":"AC","Opmerking":"P R Linkeroever"},"geometry":{"x":4.38,"y":51.22}},
 {"attributes":{"OBJECTID":5,"Straatnaam":"Blancefloerlaan","Huisnummer":"1","AC_DC":"AC","Opmerking":"P R Linkeroever"},"geometry":{"x":4.38,"y":51.22}},
 {"attributes":{"OBJECTID":6,"Type":"CCS/SAE","AC_DC":"DC","GISID":"EVChargingStation:BE*BCA*E1*1","Exploitant":"Blue Corner"},"geometry":{"x":4.41,"y":51.20}},
 {"attributes":{"OBJECTID":7,"AC_DC":"AC","GISID":"OPLAADPT_1","Start_Date":"2027-03-01","Opmerking":"Parking Kooldok"},"geometry":{"x":4.42,"y":51.23}}
]}`

func TestParse(t *testing.T) {
	var p page
	if err := json.Unmarshal([]byte(sample), &p); err != nil {
		t.Fatal(err)
	}
	conns := Parse("antwerpen", p.Features, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	if len(conns) != 6 {
		t.Fatalf("got %d connectors, want 6 (the not-yet-open one dropped)", len(conns))
	}
	if c := conns[0]; c.EVSEUID != "BE*TCB*E100004*2" || c.PlugType != "IEC_62196_T2" || c.Name != "Total Belgium · Van Notenstraat 89" || c.Address != "Van Notenstraat 89" {
		t.Errorf("street point = %+v", c)
	}
	if c := conns[1]; c.Name != "Stad Antwerpen · Parking Nationale Bank" || c.PlugType != "IEC_62196_T2" || c.CurrentType != "AC" {
		t.Errorf("car-park point = %+v", c)
	}
	ids := map[string]bool{}
	for _, c := range conns {
		if ids[c.EVSEUID] {
			t.Errorf("duplicate id %s", c.EVSEUID)
		}
		ids[c.EVSEUID] = true
	}
	if c := conns[5]; c.PlugType != "IEC_62196_T2_COMBO" || c.CurrentType != "DC" {
		t.Errorf("DC point = %+v", c)
	}
}
