package datex

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

const robustTable = `<?xml version="1.0"?><d:messageContainer xmlns:d="x"><d:payload>
 <d:publicationCreator><d:country>be</d:country><d:nationalIdentifier>N</d:nationalIdentifier></d:publicationCreator>
 <d:energyInfrastructureTable><d:energyInfrastructureSite><d:energyInfrastructureStation>
  <d:refillPoint id="A">
   <d:connector><d:connectorType>iec62196T2COMBO</d:connectorType><d:maxPowerAtSocket>150000</d:maxPowerAtSocket></d:connector>
   <d:connector><d:connectorType>iec62196T2</d:connectorType><d:maxPowerAtSocket>22000</d:maxPowerAtSocket></d:connector>
   <d:energyRate ratePolicy="adHoc">
    <d:energyPrice><d:priceType>pricePerKWh</d:priceType><d:value>0.50</d:value><d:taxIncluded>false</d:taxIncluded><d:taxRate>21</d:taxRate></d:energyPrice>
    <d:energyPrice><d:priceType>pricePerMinute</d:priceType><d:value>0.0125</d:value><d:taxIncluded>true</d:taxIncluded></d:energyPrice>
    <d:energyPrice><d:priceType>flatRate</d:priceType><d:value>1</d:value><d:taxIncluded>false</d:taxIncluded></d:energyPrice>
   </d:energyRate>
  </d:refillPoint>
  <d:refillPoint id="B"/>
 </d:energyInfrastructureStation></d:energyInfrastructureSite></d:energyInfrastructureTable>
</d:payload></d:messageContainer>`

func TestAFIRStaticXML_AllConnectorsAndGrossPrices(t *testing.T) {
	conns, tariffs, err := ParseAFIRStatic("x", []byte(robustTable))
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 3 {
		t.Fatalf("got %d connectors, want 2 of A and 1 of B: %+v", len(conns), conns)
	}
	a1, a2 := conns[0], conns[1]
	if a1.ConnectorID != "1" || a1.PowerKW != 150 || a1.CurrentType != "DC" || a1.TariffID != "A" ||
		a2.ConnectorID != "2" || a2.PowerKW != 22 || a2.CurrentType != "AC" || a2.TariffID != "A" {
		t.Errorf("connectors = %+v", conns)
	}
	want := map[string]float64{
		"ENERGY": 0.605, // net + the stated 21%
		"TIME":   0.75,  // 0.0125/min, not rounded to 0.8
		"FLAT":   1.21,  // net without a rate: Belgian VAT
	}
	for _, c := range tariffs["A"].Elements[0].PriceComponents {
		if c.Price != want[c.Type] {
			t.Errorf("%s = %v, want %v", c.Type, c.Price, want[c.Type])
		}
	}
	// The push path decodes the same document whole and must agree.
	doc, err := ParseAFIR([]byte(strings.Replace(robustTable, "<d:payload>", `<d:payload type="EnergyInfrastructureTablePublication">`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc.Tariffs, tariffs) || len(doc.Connectors) != 3 {
		t.Errorf("push path differs: %+v", doc)
	}
}

func TestDatexXML_AllConnectors(t *testing.T) {
	conns, _, err := Parse("x", []byte(robustTable[strings.Index(robustTable, "<d:payload>"):strings.Index(robustTable, "</d:messageContainer>")]))
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 3 || conns[0].PowerKW != 150 || conns[1].ConnectorID != "2" || conns[1].PowerKW != 22 {
		t.Errorf("connectors = %+v", conns)
	}
}

const robustStatus = `<p><publicationCreator><country>be</country></publicationCreator>
 <energyInfrastructureSiteStatus><reference id="s"/><energyInfrastructureStationStatus>
  <refillPointStatus><reference id="A"/><status>available</status></refillPointStatus>
  <refillPointStatus><reference id="B"/><status>charging</status>
   <energyRateUpdate><energyPrice><priceType>pricePerKWh</priceType><value>0.4</value><taxIncluded>false</taxIncluded></energyPrice></energyRateUpdate></refillPointStatus>
  <energyRateUpdate><energyPrice><priceType>pricePerKWh</priceType><value>0.3</value></energyPrice></energyRateUpdate>
 </energyInfrastructureStationStatus></energyInfrastructureSiteStatus>
 <energyInfrastructureStatus><energyInfrastructureStationStatus>
  <refillPointStatus><reference>C</reference><status>outOfOrder</status></refillPointStatus>
 </energyInfrastructureStationStatus></energyInfrastructureStatus></p>`

func TestReadAFIRStatus(t *testing.T) {
	for name, doc := range map[string]string{"root": robustStatus, "payload": "<c>" + strings.NewReplacer("<p>", "<payload>", "</p>", "</payload>").Replace(robustStatus) + "</c>"} {
		st, err := ReadAFIRStatus(iotest.OneByteReader(strings.NewReader(doc)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(st) != 3 || st["A"].Status != "AVAILABLE" || st["B"].Status != "CHARGING" || st["C"].Status != "OUTOFORDER" {
			t.Fatalf("%s: %+v", name, st)
		}
		if a, b := st["A"].Tariff, st["B"].Tariff; a == nil || b == nil ||
			a.Elements[0].PriceComponents[0].Price != 0.3 || b.Elements[0].PriceComponents[0].Price != 0.484 {
			t.Errorf("%s: tariffs A=%+v B=%+v", name, a, b)
		}
	}
}

// A document that stops early is an error at every point, never a short result.
func TestReadAFIR_Truncated(t *testing.T) {
	for i := 0; i < len(robustStatus); i += 7 {
		if st, err := ReadAFIRStatus(strings.NewReader(robustStatus[:i])); err == nil {
			t.Fatalf("status cut at %d: got %d points and no error", i, len(st))
		}
	}
	for i := 0; i < len(robustTable); i += 11 {
		if c, _, err := ReadAFIRStatic("x", strings.NewReader(robustTable[:i])); err == nil {
			t.Fatalf("table cut at %d: got %d connectors and no error", i, len(c))
		}
	}
	broken := errors.New("connection reset by peer")
	if _, err := ReadAFIRStatus(io.MultiReader(strings.NewReader(robustStatus[:200]), iotest.ErrReader(broken))); !errors.Is(err, broken) {
		t.Errorf("read error lost: %v", err)
	}
}

func TestParseAFIRJSON_MalformedPublicationIsAnError(t *testing.T) {
	bad := `{"aegiEnergyInfrastructureStatusPublication":{"energyInfrastructureSiteStatus":{"not":"a list"}}}`
	for _, doc := range []string{bad, `{"payload":` + bad + `}`, `{"payload":[` + bad + `]}`} {
		if d, err := ParseAFIRJSON([]byte(doc)); err == nil {
			t.Errorf("%s: kind %q and no error", doc, d.Kind)
		}
	}
	if d, err := ParseAFIRJSON([]byte(`{"payload":["ping",{"commonGenericPublication":{}}]}`)); err != nil || d.Kind != "" {
		t.Errorf("test push: %+v, %v; want Kind \"\"", d, err)
	}
}
