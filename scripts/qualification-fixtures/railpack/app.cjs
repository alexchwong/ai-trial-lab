const http = require("node:http");
const isNumber = require("is-number");

http.createServer((request, response) => {
  if (request.url !== "/is-number/42") {
    response.writeHead(404).end();
    return;
  }
  response.writeHead(200).end(JSON.stringify({isNumber: isNumber("42")}));
}).listen(process.env.PORT || 8080, "0.0.0.0");
