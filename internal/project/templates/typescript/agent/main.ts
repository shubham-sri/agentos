// Your agent. Any Node code or framework works here.
// Files you want to keep go in /workspace. Add packages to package.json.
const api = process.env.AGENTOS_URL + "/v1";

const goal = await (await fetch(api + "/goal")).json();
console.log("My goal:", goal.sandbox);
console.log('Waiting. In another terminal, try: agentos send "hello"');

while (true) {
  const response = await fetch(api + "/messages/next?wait=25");
  if (response.status === 204) continue; // nothing yet
  const message = await response.json();
  await fetch(api + "/messages", {
    method: "POST",
    body: JSON.stringify({ to: "user", text: `From ${message.from}: ${message.text}` }),
  });
}
