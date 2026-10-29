// Grafana Cloud k6 settings, used only when K6_CLOUD_PROJECT_ID is set: the
// same scripts run with plain `k6 run` (no Grafana) or in Grafana Cloud.
//
//   K6_CLOUD_PROJECT_ID  Grafana Cloud k6 project to file runs under
//   LOAD_ZONE            where Grafana runs the VUs (default Ashburn, next to
//                        our us-east-1 servers)
export function cloud(testName) {
	if (!__ENV.K6_CLOUD_PROJECT_ID) return undefined;
	return {
		projectID: Number(__ENV.K6_CLOUD_PROJECT_ID),
		name: `spawn ${testName}`,
		distribution: {
			main: { loadZone: __ENV.LOAD_ZONE || 'amazon:us:ashburn', percent: 100 },
		},
	};
}
