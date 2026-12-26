<?php

declare(strict_types=1);

namespace Temporal\Tests\Nexus;

use Temporal\Nexus\Attribute\Operation;
use Temporal\Nexus\Attribute\Service;

#[Service(name: 'GreetingService')]
interface GreetingService
{
    #[Operation]
    public function greet(string $name): string;

    #[Operation]
    public function greetAsync(string $name): string;

    #[Operation]
    public function fail(string $name): string;

    #[Operation]
    public function badRequest(string $name): string;

    #[Operation]
    public function cancelOperation(string $name): string;

    #[Operation]
    public function echoHeader(string $name): string;

    #[Operation]
    public function waitForCancel(string $name): string;
}
