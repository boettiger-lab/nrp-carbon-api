// Package grid maps an NRP node's site to the carbon intensity of its power grid.
//
// Sites come from the topology.kubernetes.io/zone label NRP puts on every node.
// Intensities are EPA eGRID2023 (rev 2) subregion annual CO2 total output
// emission rates (sheet SRL23, column SRCO2RTA, lb/MWh × 0.45359237/1000).
// https://www.epa.gov/egrid
package grid

import "strings"

// Rates is kg CO2 per kWh by eGRID subregion.
var Rates = map[string]float64{
	"AZNM": 0.3192, "CAMX": 0.1943, "ERCT": 0.3329, "FRCC": 0.3548, "HIOA": 0.6756,
	"MROW": 0.4174, "NEWE": 0.2446, "NWPP": 0.2866, "NYCW": 0.3921, "NYUP": 0.1098,
	"RFCE": 0.2708, "RFCM": 0.4403, "RFCW": 0.4134, "RMPA": 0.4702, "SPNO": 0.3910,
	"SPSO": 0.3956, "SRMV": 0.3355, "SRMW": 0.5624, "SRSO": 0.3821, "SRTV": 0.4074,
	"SRVC": 0.2692,
}

// USAverage is the eGRID2023 national rate (sheet US23, USCO2RTA).
const USAverage = 0.3480

// Site is where a node is and what its grid emits.
type Site struct {
	Zone      string  `json:"zone"`
	Name      string  `json:"name"`
	Subregion string  `json:"subregion,omitempty"` // empty when the zone is not mapped
	Intensity float64 `json:"carbon_intensity_kg_per_kwh"`
}

type entry struct{ name, sub string }

var zones = map[string]entry{
	// California
	"berkeley": {"UC Berkeley, California", "CAMX"}, "caltech": {"Caltech, California", "CAMX"},
	"chico": {"Chico State, California", "CAMX"}, "cpp": {"Cal Poly Pomona, California", "CAMX"},
	"csub": {"CSU Bakersfield, California", "CAMX"}, "csumb": {"CSU Monterey Bay, California", "CAMX"},
	"csun": {"CSU Northridge, California", "CAMX"}, "csus": {"Sacramento State, California", "CAMX"},
	"csusb": {"CSU San Bernardino, California", "CAMX"}, "fresno": {"Fresno State, California", "CAMX"},
	"fullerton": {"CSU Fullerton, California", "CAMX"}, "humboldt": {"Cal Poly Humboldt, California", "CAMX"},
	"sdsu-rci": {"San Diego State, California", "CAMX"}, "stanford": {"Stanford, California", "CAMX"},
	"uci": {"UC Irvine, California", "CAMX"}, "ucla": {"UCLA, California", "CAMX"},
	"ucmerced": {"UC Merced, California", "CAMX"}, "ucr": {"UC Riverside, California", "CAMX"},
	"ucsb": {"UC Santa Barbara, California", "CAMX"}, "ucsc": {"UC Santa Cruz, California", "CAMX"},
	"ucsd": {"UC San Diego, California", "CAMX"},
	// Plains and Midwest
	"unl": {"UNL, Nebraska", "MROW"}, "sdstate": {"South Dakota State", "MROW"},
	"dsu": {"Dakota State, South Dakota", "MROW"}, "usd": {"Univ. of South Dakota", "MROW"},
	"mizzou": {"Univ. of Missouri", "SRMW"}, "truman": {"Truman State, Missouri", "SRMW"},
	"ksu": {"Kansas State", "SPNO"}, "ou": {"Univ. of Oklahoma", "SPSO"}, "osu": {"Oklahoma State", "SPSO"},
	"oru": {"Oral Roberts, Oklahoma", "SPSO"}, "university-of-tulsa": {"Univ. of Tulsa, Oklahoma", "SPSO"},
	"uchicago": {"Univ. of Chicago, Illinois", "RFCW"}, "uic": {"UIC, Illinois", "RFCW"},
	"northwestern": {"Northwestern, Illinois", "RFCW"}, "purdue": {"Purdue, Indiana", "RFCW"},
	"cwru": {"Case Western, Ohio", "RFCW"}, "umich": {"Univ. of Michigan", "RFCM"},
	"ann-arbor": {"Ann Arbor, Michigan", "RFCM"},
	// East and South
	"mghpcc": {"MGHPCC, Massachusetts", "NEWE"}, "boston": {"Boston, Massachusetts", "NEWE"},
	"nyu": {"NYU, New York City", "NYCW"}, "amnh": {"AMNH, New York City", "NYCW"},
	"albany": {"Albany, New York", "NYUP"}, "buffalo": {"Buffalo, New York", "NYUP"},
	"udel": {"Univ. of Delaware", "RFCE"}, "clemson": {"Clemson, South Carolina", "SRVC"},
	"gatech": {"Georgia Tech", "SRSO"}, "kennesaw": {"Kennesaw State, Georgia", "SRSO"},
	"UAH": {"UA Huntsville, Alabama", "SRTV"}, "miami": {"Univ. of Miami, Florida", "FRCC"},
	"uams": {"UAMS, Arkansas", "SRMV"},
	// Mountain and Pacific
	"unm": {"Univ. of New Mexico", "AZNM"}, "nmsu": {"New Mexico State", "AZNM"},
	"cheyenne": {"Cheyenne, Wyoming", "RMPA"}, "msu": {"Montana State", "NWPP"},
	"hawaii": {"Univ. of Hawaii", "HIOA"},
}

// Lookup returns the site for a zone label. An unmapped zone keeps its label,
// has no subregion, and is charged the US average: never another site's grid.
func Lookup(zone string) Site {
	e, ok := zones[zone]
	if !ok && (strings.HasPrefix(zone, "ucsd-") || strings.HasPrefix(zone, "mghpcc")) {
		e, ok = zones[strings.TrimRight(strings.SplitN(zone, "-", 2)[0], "0123456789")]
	}
	if !ok {
		name := zone
		if name == "" {
			name = "Unknown site"
		}
		return Site{Zone: zone, Name: name, Intensity: USAverage}
	}
	return Site{Zone: zone, Name: e.name, Subregion: e.sub, Intensity: Rates[e.sub]}
}
