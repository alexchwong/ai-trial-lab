const http = require("node:http");
const isNumber = require("is-number");
const { version } = require("is-number/package.json");

http.createServer((request, response) => {
  if (request.url !== "/is-number/42") {
    response.writeHead(404).end();
    return;
  }
  response.writeHead(200).end(JSON.stringify({isNumber: isNumber("42"), dependencyVersion: version}));
}).listen(process.env.PORT || 8080, "0.0.0.0");
